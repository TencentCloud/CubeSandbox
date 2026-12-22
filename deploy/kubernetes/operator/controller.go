package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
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
	// forceRetire skips the healthy-node delete-check gate on the node annotation.
	forceRetire = "cube.tencent.com/force-retire"
	// The StatefulSet controller stamps Pods with controller-revision-hash=<set name>-<revision>,
	// where the revision suffix adds up to 10 bytes, so the set name must stay within 52 bytes to
	// keep that label under the 63-byte label limit.
	maxSetNameBytes = 52
	prefixHashBytes = 6
)

var claimResource = schema.GroupVersionResource{Group: "networking.tke.cloud.tencent.com", Version: "v1", Resource: "vpcipclaims"}

type controller struct {
	client          kubernetes.Interface
	dynamic         dynamic.Interface
	namespace       string
	templateName    string
	upgradeActive   bool
	rolloutWarning  string
	pvmGateSeen     map[string]bool
	pvmGateWarnings map[string]bool
	restartRequests chan restartRequest
}

type settings struct {
	NamePrefix            string                `json:"-"`
	ServiceName           string                `json:"serviceName"`
	NodeSelector          map[string]string     `json:"computeNodeSelector"`
	Workloads             []nodeWorkload        `json:"workloads"`
	MaxUnavailable        int                   `json:"maxUnavailable"`
	Rollout               rolloutOptions        `json:"rollout"`
	DeleteOnUnlabel       bool                  `json:"deleteOnUnlabel"`
	IPClaimCleanup        string                `json:"ipClaimCleanup"`
	PrepullTimeoutSeconds int64                 `json:"prepullTimeoutSeconds"`
	ReleaseRevision       int                   `json:"releaseRevision"`
	UpgradeStrategy       upgradeStrategyConfig `json:"upgradeStrategy"`
	OpsEndpoint           string                `json:"opsEndpoint"`
	MasterEndpoint        string                `json:"masterEndpoint"`
	PVMKernelPattern      string                `json:"pvmKernelPattern"`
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
		case request := <-c.restartRequests:
			set, deadline, err := c.registerPreStop(request.ctx, request.caller)
			request.result <- restartResponse{set: set, deadline: deadline, err: err}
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
	var template *core.PodTemplateSpec
	for index := range options.Workloads {
		workload := &options.Workloads[index]
		if err := yaml.UnmarshalStrict([]byte(config.Data["template-"+workload.Name+".yaml"]), &workload.Template); err != nil {
			return nil, options, nil, fmt.Errorf("load %s: %w", workload.Name, err)
		}
		if workload.NamePrefix == "" || len(workload.NodeSelector) == 0 || workload.Template.Spec.NodeName != "" || len(workload.Template.Spec.Containers) == 0 {
			return nil, options, nil, fmt.Errorf("invalid workload %s", workload.Name)
		}
		workload.Template.Labels = labels.Merge(workload.Template.Labels, map[string]string{componentLabel: workload.Name})
		if workload.StorageBackend != "" {
			workload.StorageBackend = normalizeBackend(workload.StorageBackend)
			if template != nil || workload.Name == cubeNodeComponent || workload.StorageBackend == "xfs" {
				return nil, options, nil, fmt.Errorf("storage workload %s must use a remote backend and precede cube-node", workload.Name)
			}
		}
		if workload.Name == cubeNodeComponent {
			options.NamePrefix = workload.NamePrefix
			template = &workload.Template
		}
	}
	if template == nil || options.ServiceName == "" || len(options.NodeSelector) == 0 || options.MaxUnavailable < 1 || options.PrepullTimeoutSeconds < 1 || !template.Spec.HostPID {
		return nil, options, nil, fmt.Errorf("invalid StatefulSet settings or Pod template")
	}
	return config, options, template, nil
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
	active := make(map[string]nodeSets)
	anchors := make(map[string]*apps.StatefulSet)
	for index := range existing.Items {
		set := &existing.Items[index]
		if set.Labels[componentLabel] == cubeNodeComponent && metav1.IsControlledBy(set, config) {
			anchors[set.Annotations[targetNode]] = set
		}
	}
	busy := make(map[string]bool)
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
		component := set.Labels[componentLabel]
		if component == cubeNodeComponent || storageBackend(set) != "" {
			if err := c.reconcilePDB(ctx, set); err != nil {
				reconcileErr = errors.Join(reconcileErr, err)
			}
		}
		if node == nil || (!selector.Matches(labels.Set(node.Labels)) && (options.DeleteOnUnlabel || node.Annotations[allowDelete] == "true")) {
			if anchor := anchors[name]; component != cubeNodeComponent && anchor != nil &&
				(anchor.Spec.Replicas == nil || *anchor.Spec.Replicas != 0 || anchor.Status.ObservedGeneration < anchor.Generation || anchor.Status.Replicas != 0) {
				continue
			}
			var err error
			cleanup := "none"
			if component == cubeNodeComponent {
				cleanup = options.IPClaimCleanup
			}
			if set.Annotations[upgradePhaseKey] != "" {
				err = c.abortUpgrade(ctx, options, set, true)
			} else {
				err = c.retire(ctx, set, node, cleanup, options)
			}
			if err != nil {
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("retire %s: %w", set.Name, err))
			}
			continue
		}
		if active[name] == nil {
			active[name] = make(nodeSets)
		}
		active[name][component] = set
		if !busy[name] && (!stable(set) || set.Annotations[upgradePhaseKey] != "") {
			busy[name] = true
			unavailable++
		}
	}
	sort.Slice(nodes.Items, func(left, right int) bool { return nodes.Items[left].Name < nodes.Items[right].Name })
	c.beginPVMGatePass()
	defer c.finishPVMGatePass()
	warming := 0
	for index := range nodes.Items {
		node := &nodes.Items[index]
		live := active[node.Name]
		current := live[cubeNodeComponent]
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
		inScope := scopeErr == nil && scope.TargetNodes[node.Name]
		canStart := busy[node.Name] || unavailable+warming < options.MaxUnavailable
		phase := ""
		finishProvisioning := false
		if current != nil {
			phase = current.Annotations[upgradePhaseKey]
			finishProvisioning = phase == "" && current.Annotations[provisioningKey] != "" && stable(current)
			if current.DeletionTimestamp == nil && current.Name != desired.Name && current.Status.ReadyReplicas == 0 {
				log.Printf("replace StatefulSet %s with %s for node %s: existing set has no ready Pods", current.Name, desired.Name, node.Name)
				err := sets.Delete(ctx, current.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &current.UID}, PropagationPolicy: ptr.To(metav1.DeletePropagationForeground)})
				if err != nil && !apierrors.IsNotFound(err) {
					return err
				}
				continue
			}
		}
		if phase == "" {
			blocked, started, err := c.reconcileAuxiliaries(ctx, config, options, node, live, current == nil, inScope && !finishProvisioning, canStart, beforeCubeNode)
			reconcileErr = errors.Join(reconcileErr, err)
			if started && !busy[node.Name] {
				unavailable++
				busy[node.Name] = true
			}
			if blocked || err != nil {
				continue
			}
		}
		if current == nil {
			if _, enabled := options.workload(otelComponent, node); enabled {
				desired.Annotations[provisioningKey] = "true"
			}
			if _, err := sets.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
				return err
			}
			unavailable++
			continue
		}
		if current.DeletionTimestamp != nil {
			continue
		}
		if scaledDown(current) {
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
		if operation := current.Annotations[restartOperationKey]; operation != "" {
			reconcileErr = errors.Join(reconcileErr, c.reconcileRestart(ctx, options, node, current, live, operation))
			continue
		}
		currentHash, desiredHash := current.Annotations[hashKey], desired.Annotations[hashKey]
		pull := pendingPrepull(current, pulling)
		desiredStorage, storageChanged, stoppingBackends := options.storageChanges(config, node, live)
		if phase == applyingPhase {
			reconcileErr = errors.Join(reconcileErr, c.applyNodeUpgrade(ctx, current, desired, live, desiredStorage))
			continue
		}
		preparing := isPreparingPhase(phase)
		cancelPreparation := preparing && (!inScope || (currentHash == desiredHash && !storageChanged) || current.Annotations[upgradeStrategyKey] != options.strategy.Name())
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
		if finishProvisioning || (currentHash == desiredHash && (!inScope || !storageChanged || (phase != "" && !preparing))) || (!inScope && (phase != "" || stable(current))) {
			c.cleanupPrepull(ctx, current, pull)
			if !stable(current) {
				if err := c.recoverStuckPod(ctx, current); err != nil {
					return errors.Join(reconcileErr, err)
				}
			} else if phase != "" {
				if err := c.finalizeNodeUpgrade(ctx, options, node, current); err != nil {
					reconcileErr = errors.Join(reconcileErr, err)
				}
			} else if current.Annotations[lastReadyKey] == "" {
				current.Annotations[lastReadyKey] = currentHash
				if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
					return errors.Join(reconcileErr, err)
				}
			} else {
				provisioning := current.Annotations[provisioningKey] != ""
				blocked, started, err := c.reconcileAuxiliaries(ctx, config, options, node, live, provisioning, inScope, canStart, afterCubeNode)
				if started && !busy[node.Name] {
					unavailable++
				}
				if !blocked && err == nil && provisioning {
					delete(current.Annotations, provisioningKey)
					_, err = sets.Update(ctx, current, metav1.UpdateOptions{})
				}
				reconcileErr = errors.Join(reconcileErr, err)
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
		if (needsSlot && !canStart) || (!wasStable && !firstBoot && lastReady != desiredHash) {
			continue
		}
		prepared, err := c.prepull(ctx, current, desired, pull, options.PrepullTimeoutSeconds, options.ReleaseRevision, storagePullTargets(live, desiredStorage))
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
			if currentHash == desiredHash {
				reconcileErr = errors.Join(reconcileErr, c.recoverStuckPod(ctx, current))
				continue
			}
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
		ready, detail, err := options.strategy.Prepare(ctx, node, current, stoppingBackends)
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
			ready, detail, err = options.strategy.Prepare(ctx, node, current, stoppingBackends)
		}
		if err != nil || !ready {
			reconcileErr = errors.Join(reconcileErr, err)
			if phase != "" && (detail != "" || err == nil) {
				if err := c.updateUpgradePhase(ctx, current, strategyPhase(preparingPhase, detail)); err != nil {
					return errors.Join(reconcileErr, err)
				}
			}
			continue
		}
		if wasStable {
			current.Annotations[lastReadyKey] = currentHash
		}
		if storageChanged {
			current.Annotations[upgradePhaseKey] = applyingPhase
			_, err = sets.Update(ctx, current, metav1.UpdateOptions{})
			reconcileErr = errors.Join(reconcileErr, err)
			continue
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
	return errors.Join(reconcileErr, c.gcCollectorConfigs(ctx, config, existing.Items), c.gcCubestorConfigs(ctx, config, options, existing.Items))
}

func (c *controller) applyNodeUpgrade(ctx context.Context, current, desired *apps.StatefulSet, live nodeSets, storage []*apps.StatefulSet) error {
	for _, target := range storage {
		blocked, _, err := c.reconcileAuxiliary(ctx, live[target.Labels[componentLabel]], target, true, true)
		if err != nil || blocked {
			return err
		}
	}
	if current.Annotations[hashKey] != desired.Annotations[hashKey] {
		applyTemplate(current, desired)
	}
	current.Annotations[upgradePhaseKey] = finalizingPhase
	_, err := c.client.AppsV1().StatefulSets(c.namespace).Update(ctx, current, metav1.UpdateOptions{})
	return err
}

func (c *controller) finalizeNodeUpgrade(ctx context.Context, options settings, node *core.Node, current *apps.StatefulSet) error {
	strategy, err := c.strategyForSet(options, current)
	if err != nil {
		return err
	}
	done, detail, err := strategy.Finalize(ctx, node, current)
	if err != nil {
		return err
	}
	next := ""
	if !done {
		next = strategyPhase(finalizingPhase, detail)
	}
	return c.updateUpgradePhase(ctx, current, next)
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
	delete(set.Annotations, restartOperationKey)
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
	if pod.Labels[componentLabel] == "" {
		pod.Labels[componentLabel] = cubeNodeComponent
	}
	pod.Labels[nodeKey] = key
	metadata := labels.Merge(pod.Labels, map[string]string{managedLabel: managedValue, nodeHash: hash})
	encoded, _ := json.Marshal(pod)
	prefix := options.NamePrefix
	if len(prefix) > maxSetNameBytes-1-len(key) {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(prefix)))
		// The hashed form is <prefix>-<6 hex>-<key>, so cap the kept prefix at
		// maxSetNameBytes - 1 - prefixHashBytes - 1 - len(key) bytes.
		keep := maxSetNameBytes - 1 - prefixHashBytes - 1 - len(key)
		prefix = strings.TrimRight(prefix[:keep], "-.") + "-" + digest[:prefixHashBytes]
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
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{nodeKey: key, "app.kubernetes.io/instance": pod.Labels["app.kubernetes.io/instance"], componentLabel: pod.Labels[componentLabel]}},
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

func (c *controller) retire(ctx context.Context, set *apps.StatefulSet, node *core.Node, cleanup string, options settings) error {
	sets := c.client.AppsV1().StatefulSets(c.namespace)
	if set.DeletionTimestamp != nil {
		return nil
	}
	if set.Spec.Replicas == nil || *set.Spec.Replicas != 0 {
		allowed, err := c.retireAllowed(ctx, set, node, options)
		if err != nil || !allowed {
			return err
		}
		set.Spec.Replicas = ptr.To[int32](0)
		_, err = sets.Update(ctx, set, metav1.UpdateOptions{})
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
		if set.Status.ObservedGeneration < set.Generation || set.Status.Replicas != 0 {
			return nil
		}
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
	if err := c.deleteNodeBeforeSetRemoval(ctx, set, node, options); err != nil {
		return err
	}
	return sets.Delete(ctx, set.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &set.UID}, PropagationPolicy: ptr.To(metav1.DeletePropagationForeground)})
}

func (c *controller) retireAllowed(ctx context.Context, set *apps.StatefulSet, node *core.Node, options settings) (bool, error) {
	if options.OpsEndpoint == "" || set.Labels[componentLabel] != cubeNodeComponent ||
		node == nil || !nodeReady(node) || node.Annotations[forceRetire] == "true" {
		return true, nil
	}
	name := strings.TrimSpace(set.Annotations[targetNode])
	if name == "" {
		name = node.Name
	}
	api := upgradeAPI{client: upgradeHTTPClient, ops: strings.TrimRight(options.OpsEndpoint, "/")}
	check, err := api.deleteCheck(ctx, name)
	if err != nil {
		if isAPINotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("delete-check retiring node %s: %w", name, err)
	}
	if !check.Isolated {
		if err := api.isolate(ctx, name, true, isolateDetailRetire); err != nil {
			if isAPINotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("isolate retiring node %s: %w", name, err)
		}
		// Let the next reconcile pass observe the isolation sync before scaling
		// down, so CubeMaster has time to stop scheduling new sandboxes.
		return false, nil
	}
	if !check.CanDelete {
		log.Printf("defer retiring node %s: waiting for sandboxes/uploads to drain (live=%d, specs=%d, paused=%d, snapshot_refs=%d, uploading_snapshots=%d, jfs_staging_blocks=%d)",
			name, check.LiveSandboxes, check.SandboxSpecs, check.PauseSnapshots,
			check.SnapshotRuntimeRefs, check.UploadingSnapshots, check.JFSStagingBlocks)
		return false, nil
	}
	return true, nil
}

func (c *controller) deleteNodeBeforeSetRemoval(ctx context.Context, set *apps.StatefulSet, node *core.Node, options settings) error {
	if options.OpsEndpoint == "" || set.Labels[componentLabel] != cubeNodeComponent || node == nil {
		return nil
	}
	name := strings.TrimSpace(set.Annotations[targetNode])
	if name == "" {
		name = node.Name
	}
	api := upgradeAPI{client: upgradeHTTPClient, ops: strings.TrimRight(options.OpsEndpoint, "/")}
	if err := api.deleteNode(ctx, name); err != nil {
		if isAPIStatus(err, http.StatusConflict) {
			log.Printf("WARNING: node %s still has control-plane state; deleting its cube-node StatefulSet anyway: %v", name, err)
			return nil
		}
		return fmt.Errorf("delete node %s from CubeOps: %w", name, err)
	}
	return nil
}
