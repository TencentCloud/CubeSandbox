package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	managedLabel = "cube.tencent.com/managed-by"
	managedValue = "cube-node-operator"
	targetNode   = "cube.tencent.com/target-node"
	nodeHash     = "cube.tencent.com/node-name-hash"
	nodeKey      = "cube.tencent.com/node-key"
	hashKey      = "cube.tencent.com/template-hash"
	lastReadyKey = "cube.tencent.com/last-ready-template-hash"
	allowDelete  = "cube.tencent.com/allow-sts-delete"
)

var claimResource = schema.GroupVersionResource{Group: "networking.tke.cloud.tencent.com", Version: "v1", Resource: "vpcipclaims"}

type controller struct {
	client         kubernetes.Interface
	dynamic        dynamic.Interface
	namespace      string
	templateName   string
	upgradeActive  bool
	rolloutWarning string
}

type settings struct {
	NamePrefix            string                `json:"namePrefix"`
	ServiceName           string                `json:"serviceName"`
	NodeSelector          map[string]string     `json:"nodeSelector"`
	MaxUnavailable        int                   `json:"maxUnavailable"`
	Rollout               rolloutOptions        `json:"rollout"`
	DeleteOnUnlabel       bool                  `json:"deleteOnUnlabel"`
	IPClaimCleanup        string                `json:"ipClaimCleanup"`
	PrepullTimeoutSeconds int64                 `json:"prepullTimeoutSeconds"`
	ReleaseRevision       int                   `json:"releaseRevision"`
	UpgradeStrategy       upgradeStrategyConfig `json:"upgradeStrategy"`
	OpsEndpoint           string                `json:"opsEndpoint"`
	MasterEndpoint        string                `json:"masterEndpoint"`
	strategy              upgradeStrategy
}

func (c *controller) leaseMeta() metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: c.namespace, Name: c.templateName}
}

func (c *controller) run(ctx context.Context) {
	nodes := informers.NewSharedInformerFactory(c.client, 0)
	workloads := informers.NewSharedInformerFactoryWithOptions(c.client, 0, informers.WithNamespace(c.namespace), informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
		opts.LabelSelector = managedLabel + "=" + managedValue
	}))
	configuration := informers.NewSharedInformerFactoryWithOptions(c.client, 0, informers.WithNamespace(c.namespace), informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
		opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", c.templateName).String()
	}))
	changed := make(chan struct{}, 1)
	signal := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	events := cache.ResourceEventHandlerFuncs{AddFunc: func(any) { signal() }, UpdateFunc: func(any, any) { signal() }, DeleteFunc: func(any) { signal() }}
	for _, watcher := range []cache.SharedIndexInformer{nodes.Core().V1().Nodes().Informer(), workloads.Apps().V1().StatefulSets().Informer(), configuration.Core().V1().ConfigMaps().Informer()} {
		if _, err := watcher.AddEventHandler(events); err != nil {
			log.Printf("watch: %v", err)
			return
		}
		go watcher.RunWithContext(ctx)
	}
	tick := time.NewTimer(0)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-tick.C:
		}
		if err := c.reconcile(ctx); err != nil && ctx.Err() == nil {
			log.Printf("reconcile: %v", err)
		}
		delay := 5 * time.Second
		if c.upgradeActive {
			delay = time.Second
		}
		tick.Reset(delay)
	}
}

func (c *controller) loadConfig(ctx context.Context) (*core.ConfigMap, settings, *core.PodTemplateSpec, error) {
	var options settings
	config, err := c.client.CoreV1().ConfigMaps(c.namespace).Get(ctx, c.templateName, metav1.GetOptions{})
	if err != nil {
		return nil, options, nil, err
	}
	if err := json.Unmarshal([]byte(config.Data["settings.json"]), &options); err != nil {
		return nil, options, nil, err
	}
	options.strategy, err = c.newUpgradeStrategy(options)
	if err != nil {
		return nil, options, nil, err
	}
	var template core.PodTemplateSpec
	if err := yaml.UnmarshalStrict([]byte(config.Data["pod-template.yaml"]), &template); err != nil {
		return nil, options, nil, err
	}
	if options.NamePrefix == "" || options.ServiceName == "" || len(options.NodeSelector) == 0 || options.MaxUnavailable < 1 || options.PrepullTimeoutSeconds < 1 || !template.Spec.HostPID || template.Spec.NodeName != "" || len(template.Spec.Containers) == 0 {
		return nil, options, nil, fmt.Errorf("invalid StatefulSet settings or Pod template")
	}
	return config, options, &template, nil
}

func (c *controller) reconcile(ctx context.Context) error {
	c.upgradeActive = false
	config, options, template, err := c.loadConfig(ctx)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.reconcileNodes(ctx, config, options, template)
}

func (c *controller) reconcileNodes(ctx context.Context, config *core.ConfigMap, options settings, template *core.PodTemplateSpec) error {
	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	selector := labels.SelectorFromSet(options.NodeSelector)
	targets := make(map[string]*core.Node)
	var computeNodes []core.Node
	for index := range nodes.Items {
		node := &nodes.Items[index]
		targets[node.Name] = node
		if selector.Matches(labels.Set(node.Labels)) {
			computeNodes = append(computeNodes, *node)
		}
	}
	scope := evaluateRolloutScope(computeNodes, options.Rollout)
	scopeErr := scope.validate(computeNodes, options.Rollout)
	warning := ""
	if scopeErr != nil {
		warning = scopeErr.Error()
	}
	if warning != c.rolloutWarning && warning != "" {
		log.Printf("WARNING: %s", warning)
	}
	c.rolloutWarning = warning
	sets := c.client.AppsV1().StatefulSets(c.namespace)
	existing, err := sets.List(ctx, metav1.ListOptions{LabelSelector: managedLabel + "=" + managedValue})
	if err != nil {
		return err
	}
	pulls, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: prepullSelector})
	if err != nil {
		return err
	}
	pulling := make(map[string]*core.Pod, len(pulls.Items))
	for index := range pulls.Items {
		pod := &pulls.Items[index]
		pulling[pod.Name] = pod
	}
	active := make(map[string]*apps.StatefulSet)
	var reconcileErr error
	unavailable := 0
	for index := range existing.Items {
		set := &existing.Items[index]
		if !metav1.IsControlledBy(set, config) {
			continue
		}
		name := set.Annotations[targetNode]
		node := targets[name]
		if set.Annotations[upgradePhaseKey] != "" {
			c.upgradeActive = true
		}
		if node == nil || (!selector.Matches(labels.Set(node.Labels)) && (options.DeleteOnUnlabel || node.Annotations[allowDelete] == "true")) {
			var err error
			if set.Annotations[upgradePhaseKey] != "" {
				err = c.abortUpgrade(ctx, options, set, true)
			} else {
				err = c.retire(ctx, set, node, options.IPClaimCleanup)
			}
			if err != nil {
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("retire %s: %w", set.Name, err))
			}
			continue
		}
		active[name] = set
		if !stable(set) || set.Annotations[upgradePhaseKey] != "" {
			unavailable++
		}
	}
	sort.Slice(nodes.Items, func(left, right int) bool { return nodes.Items[left].Name < nodes.Items[right].Name })
	warming := 0
	for index := range nodes.Items {
		node := &nodes.Items[index]
		current := active[node.Name]
		if !selector.Matches(labels.Set(node.Labels)) {
			if current != nil {
				c.cleanupPrepull(ctx, current, pendingPrepull(current, pulling))
				if current.Annotations[upgradePhaseKey] != "" {
					reconcileErr = errors.Join(reconcileErr, c.abortUpgrade(ctx, options, current, false))
				}
			}
			continue
		}
		desired := desiredSet(config, options, template, node.Name)
		if current == nil {
			if _, err := sets.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
				return err
			}
			unavailable++
			continue
		}
		if current.DeletionTimestamp != nil {
			continue
		}
		if current.Spec.Replicas != nil && *current.Spec.Replicas == 0 {
			current.Spec.Replicas = desired.Spec.Replicas
			if scopeErr == nil && scope.TargetNodes[node.Name] {
				current.Spec.Template = desired.Spec.Template
				current.Annotations[hashKey] = desired.Annotations[hashKey]
				current.Annotations[upgradeStrategyKey] = options.strategy.Name()
			}
			if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
				return err
			}
			continue
		}
		currentHash, desiredHash := current.Annotations[hashKey], desired.Annotations[hashKey]
		pull := pendingPrepull(current, pulling)
		phase := current.Annotations[upgradePhaseKey]
		inScope := scopeErr == nil && scope.TargetNodes[node.Name]
		preparing := phase == preparingPhase || strings.HasPrefix(phase, preparingPhase+":")
		cancelPreparation := preparing && (!inScope || currentHash == desiredHash || current.Annotations[upgradeStrategyKey] != options.strategy.Name())
		cancelFinalization := inScope && phase != "" && !preparing && currentHash != desiredHash && stable(current)
		if cancelPreparation || cancelFinalization {
			if cancelPreparation {
				c.cleanupPrepull(ctx, current, pull)
			}
			if err := c.abortUpgrade(ctx, options, current, false); err != nil {
				reconcileErr = errors.Join(reconcileErr, err)
			}
			continue
		}
		if currentHash == desiredHash || (!inScope && phase != "") {
			c.cleanupPrepull(ctx, current, pull)
			if !stable(current) {
				if err := c.recoverStuckPod(ctx, current); err != nil {
					return errors.Join(reconcileErr, err)
				}
			} else if phase != "" {
				strategy, err := c.strategyForSet(options, current)
				if err != nil {
					reconcileErr = errors.Join(reconcileErr, err)
					continue
				}
				done, detail, err := strategy.Finalize(ctx, node, current)
				if err == nil {
					next := ""
					if !done {
						next = strategyPhase(finalizingPhase, detail)
					}
					err = c.updateUpgradePhase(ctx, current, next)
				}
				if err != nil {
					reconcileErr = errors.Join(reconcileErr, err)
				}
			} else if current.Annotations[lastReadyKey] == "" {
				current.Annotations[lastReadyKey] = currentHash
				if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
					return errors.Join(reconcileErr, err)
				}
			}
			continue
		}
		if !inScope {
			c.cleanupPrepull(ctx, current, pull)
			continue
		}
		wasStable := stable(current)
		lastReady := current.Annotations[lastReadyKey]
		needsSlot := wasStable && phase == ""
		firstBoot := lastReady == "" && current.Status.ReadyReplicas == 0
		if (needsSlot && unavailable+warming >= options.MaxUnavailable) || (!wasStable && !firstBoot && lastReady != desiredHash) {
			continue
		}
		prepared, err := c.prepull(ctx, current, desired, pull, options.PrepullTimeoutSeconds, options.ReleaseRevision)
		if err != nil {
			log.Printf("pre-pull for %s: %v", node.Name, err)
		}
		if !prepared {
			if needsSlot {
				warming++
			}
			continue
		}
		if !preparing && (phase != "" || !wasStable) {
			current.Spec.Template = desired.Spec.Template
			current.Annotations[hashKey] = desiredHash
			if phase == "" {
				current.Annotations[upgradeStrategyKey] = options.strategy.Name()
			}
			if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
				return errors.Join(reconcileErr, err)
			}
			continue
		}
		ready, detail, err := options.strategy.Prepare(ctx, node, current)
		if needsSlot && (ready || detail != "" || err != nil) {
			unavailable++
		}
		if err == nil && !ready && phase == "" && detail != "" {
			current.Annotations[upgradeStrategyKey] = options.strategy.Name()
			current.Annotations[upgradePhaseKey] = strategyPhase(preparingPhase, detail)
			current, err = sets.Update(ctx, current, metav1.UpdateOptions{})
			if err != nil {
				return errors.Join(reconcileErr, err)
			}
			phase = current.Annotations[upgradePhaseKey]
			c.upgradeActive = true
			ready, detail, err = options.strategy.Prepare(ctx, node, current)
		}
		if err != nil {
			reconcileErr = errors.Join(reconcileErr, err)
			continue
		}
		if !ready {
			if phase != "" {
				if err := c.updateUpgradePhase(ctx, current, strategyPhase(preparingPhase, detail)); err != nil {
					return errors.Join(reconcileErr, err)
				}
			}
			continue
		}
		if wasStable {
			current.Annotations[lastReadyKey] = currentHash
		}
		current.Spec.Template = desired.Spec.Template
		current.Annotations[hashKey] = desiredHash
		current.Annotations[upgradeStrategyKey] = options.strategy.Name()
		delete(current.Annotations, upgradePhaseKey)
		if detail != "" {
			current.Annotations[upgradePhaseKey] = strategyPhase(finalizingPhase, detail)
		}
		if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	return reconcileErr
}

func (c *controller) updateUpgradePhase(ctx context.Context, set *apps.StatefulSet, phase string) error {
	if set.Annotations[upgradePhaseKey] == phase {
		return nil
	}
	if phase == "" {
		delete(set.Annotations, upgradePhaseKey)
	} else {
		set.Annotations[upgradePhaseKey] = phase
	}
	_, err := c.client.AppsV1().StatefulSets(c.namespace).Update(ctx, set, metav1.UpdateOptions{})
	return err
}

func (c *controller) abortUpgrade(ctx context.Context, options settings, set *apps.StatefulSet, retiring bool) error {
	strategy, err := c.strategyForSet(options, set)
	if err != nil {
		return err
	}
	if done, err := strategy.Abort(ctx, set, retiring); !done || err != nil {
		return err
	}
	return c.updateUpgradePhase(ctx, set, "")
}

const revisionLabel = "controller-revision-hash"

func podReady(pod *core.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == core.PodReady {
			return condition.Status == core.ConditionTrue
		}
	}
	return false
}

func (c *controller) recoverStuckPod(ctx context.Context, set *apps.StatefulSet) error {
	if set.Status.ObservedGeneration < set.Generation || set.Status.UpdateRevision == "" {
		return nil
	}
	pods := c.client.CoreV1().Pods(c.namespace)
	pod, err := pods.Get(ctx, set.Name+"-0", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	revision := pod.Labels[revisionLabel]
	if !metav1.IsControlledBy(pod, set) || pod.DeletionTimestamp != nil || podReady(pod) || revision == "" || revision == set.Status.UpdateRevision {
		return nil
	}
	log.Printf("replace unready Pod %s at revision %s with %s", pod.Name, revision, set.Status.UpdateRevision)
	err = pods.Delete(ctx, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func stable(set *apps.StatefulSet) bool {
	status := set.Status
	return set.DeletionTimestamp == nil && status.ObservedGeneration >= set.Generation &&
		status.ReadyReplicas == 1 && status.UpdatedReplicas == 1 &&
		status.CurrentRevision != "" && status.CurrentRevision == status.UpdateRevision
}

func desiredSet(config *core.ConfigMap, options settings, template *core.PodTemplateSpec, node string) *apps.StatefulSet {
	key, hash := nodeIdentity(node)
	pod := template.DeepCopy()
	pod.Spec.NodeSelector = nil
	bindNode(&pod.Spec, node)
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[nodeKey] = key
	metadata := labels.Merge(pod.Labels, map[string]string{managedLabel: managedValue, nodeHash: hash})
	encoded, _ := json.Marshal(pod)
	prefix := options.NamePrefix
	if len(prefix) > 60-len(key) {
		prefix = strings.TrimRight(prefix[:60-len(key)], "-.")
	}
	return &apps.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: prefix + "-" + key, Namespace: config.Namespace, Labels: metadata,
			Annotations:     map[string]string{targetNode: node, hashKey: fmt.Sprintf("%x", sha256.Sum256(encoded)), upgradeStrategyKey: options.UpgradeStrategy.Type},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: config.Name, UID: config.UID, Controller: ptr.To(true)}},
		},
		Spec: apps.StatefulSetSpec{
			Replicas: ptr.To[int32](1), ServiceName: options.ServiceName, PodManagementPolicy: apps.OrderedReadyPodManagement,
			UpdateStrategy: apps.StatefulSetUpdateStrategy{Type: apps.RollingUpdateStatefulSetStrategyType},
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{nodeKey: key, "app.kubernetes.io/instance": pod.Labels["app.kubernetes.io/instance"], "app.kubernetes.io/component": "cube-node"}},
			Template:       *pod,
		},
	}
}

func nodeIdentity(node string) (string, string) {
	base := strings.Map(func(ch rune) rune {
		if ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' {
			return ch
		}
		return '-'
	}, strings.ToLower(node))
	base = strings.Trim(base, "-")
	if len(base) > 30 {
		base = strings.TrimRight(base[:30], "-")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(node)))
	return base + "-" + digest[:8], digest[:12]
}

func bindNode(pod *core.PodSpec, node string) {
	if pod.Affinity == nil {
		pod.Affinity = &core.Affinity{}
	}
	if pod.Affinity.NodeAffinity == nil {
		pod.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	affinity := pod.Affinity.NodeAffinity
	if affinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		affinity.RequiredDuringSchedulingIgnoredDuringExecution = &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{}}}
	}
	terms := affinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for index := range terms {
		terms[index].MatchFields = append(terms[index].MatchFields, core.NodeSelectorRequirement{Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{node}})
	}
	for _, condition := range []string{"unschedulable", "memory-pressure", "disk-pressure", "pid-pressure"} {
		pod.Tolerations = append(pod.Tolerations, core.Toleration{Key: "node.kubernetes.io/" + condition, Operator: core.TolerationOpExists, Effect: core.TaintEffectNoSchedule})
	}
	for _, condition := range []string{"not-ready", "unreachable"} {
		pod.Tolerations = append(pod.Tolerations, core.Toleration{Key: "node.kubernetes.io/" + condition, Operator: core.TolerationOpExists, Effect: core.TaintEffectNoExecute})
	}
}

func nodeReady(node *core.Node) bool {
	if node == nil || node.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == core.NodeReady {
			return condition.Status == core.ConditionTrue
		}
	}
	return false
}

func (c *controller) retire(ctx context.Context, set *apps.StatefulSet, node *core.Node, cleanup string) error {
	sets := c.client.AppsV1().StatefulSets(c.namespace)
	if set.DeletionTimestamp != nil {
		return nil
	}
	if set.Spec.Replicas == nil || *set.Spec.Replicas != 0 {
		set.Spec.Replicas = ptr.To[int32](0)
		_, err := sets.Update(ctx, set, metav1.UpdateOptions{})
		return err
	}
	pod := set.Name + "-0"
	_, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, pod, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	if cleanup == "tke-vpcipclaim" {
		if !nodeReady(node) {
			return nil
		}
		claims := c.dynamic.Resource(claimResource).Namespace(c.namespace)
		if err := claims.Delete(ctx, pod, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if _, err := claims.Get(ctx, pod, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return err
		}
	}
	return sets.Delete(ctx, set.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &set.UID}, PropagationPolicy: ptr.To(metav1.DeletePropagationForeground)})
}
