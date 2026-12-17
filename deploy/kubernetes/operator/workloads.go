package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
)

const (
	componentLabel         = "app.kubernetes.io/component"
	cubeNodeComponent      = "cube-node"
	cubestorComponent      = "cube-cubestor"
	cubestorConfigLabel    = "cube.tencent.com/cubestor-config"
	instanceLabel          = "app.kubernetes.io/instance"
	juiceComponent         = "cube-juicefs"
	otelComponent          = "node-otelcol"
	pvmComponent           = "cube-node-pvm"
	applyingPhase          = "applying"
	provisioningKey        = "cube.tencent.com/provisioning"
	collectorLabel         = "cube.tencent.com/node-otelcol-config"
	collectorConfig        = "config-node-otelcol.yaml"
	storageBackendKey      = "cube.tencent.com/storage-backend"
	cubestorConfigGCMinAge = 5 * time.Minute
)

var cubestorConfigGCNow = time.Now

type nodeWorkload struct {
	Name           string               `json:"name"`
	NamePrefix     string               `json:"namePrefix"`
	NodeSelector   map[string]string    `json:"nodeSelector"`
	StorageBackend string               `json:"storageBackend"`
	Template       core.PodTemplateSpec `json:"-"`
}

func storageBackend(set *apps.StatefulSet) string {
	if backend := set.Annotations[storageBackendKey]; backend != "" {
		return normalizeBackend(backend)
	}
	if set.Labels[componentLabel] == juiceComponent {
		return "jfs"
	}
	return ""
}

func (s settings) storageChanges(config *core.ConfigMap, node *core.Node, live nodeSets) (desired []*apps.StatefulSet, changed bool, stopping []string) {
	for _, workload := range s.Workloads {
		if workload.StorageBackend == "" || !workload.matches(node) {
			continue
		}
		target := workload.desired(config, s, node.Name)
		desired = append(desired, target)
		current := live[workload.Name]
		if current == nil || scaledDown(current) || current.Annotations[hashKey] != target.Annotations[hashKey] {
			changed = true
			if current != nil && !scaledDown(current) {
				backend := storageBackend(current)
				if backend == "" {
					backend = workload.StorageBackend
				}
				stopping = append(stopping, backend)
			}
		}
	}
	return desired, changed, stopping
}

type nodeSets map[string]*apps.StatefulSet

type position bool

const (
	beforeCubeNode position = false
	afterCubeNode  position = true
)

func (w nodeWorkload) matches(node *core.Node) bool {
	return labels.SelectorFromSet(w.NodeSelector).Matches(labels.Set(node.Labels))
}

// breToRE2 converts a GNU grep BRE pattern (as used by DESIRED_KERNEL_PATTERN
// in shell scripts) into an RE2 pattern for Go's regexp package.
func breToRE2(pattern string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if inClass {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(pattern) {
				i++
				b.WriteByte(pattern[i])
			} else if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			b.WriteByte(ch)
			continue
		}
		if ch == '\\' && i+1 < len(pattern) {
			next := pattern[i+1]
			switch next {
			case '(', ')', '|', '+', '?', '{', '}':
				b.WriteByte(next)
			default:
				b.WriteByte('\\')
				b.WriteByte(next)
			}
			i++
			continue
		}
		switch ch {
		case '(', ')', '|', '+', '?', '{', '}':
			b.WriteByte('\\')
			b.WriteByte(ch)
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// nodeRunsPVMKernel reports whether the node is already running a host kernel
// matching desiredKernelPattern. Empty kernel versions or patterns fail closed.
func nodeRunsPVMKernel(node *core.Node, pattern string) bool {
	if node == nil || pattern == "" {
		return false
	}
	kernel := strings.TrimSpace(node.Status.NodeInfo.KernelVersion)
	if kernel == "" {
		return false
	}
	re, err := regexp.Compile(breToRE2(pattern))
	if err != nil {
		return false
	}
	return re.MatchString(kernel)
}

// Existing non-PVM compute nodes already run cube-node on a non-PVM host kernel.
// In-place conversion to PVM is unsupported because sandbox templates use
// different guest kernels and PVM bootstrap would reboot the active node.
// New nodes (no cube-node yet) keep the automatic PVM-first path, and nodes
// already running a PVM host kernel may recover/manage cube-node-pvm normally.
func blocksInPlacePVM(workloadName string, cubeNode *apps.StatefulSet, node *core.Node, pattern string) bool {
	return workloadName == pvmComponent && cubeNode != nil && !nodeRunsPVMKernel(node, pattern)
}

func (c *controller) beginPVMGatePass() {
	c.pvmGateSeen = map[string]bool{}
}

func (c *controller) noteInPlacePVMBlock(node string) {
	if c.pvmGateSeen == nil {
		c.pvmGateSeen = map[string]bool{}
	}
	c.pvmGateSeen[node] = true
	if c.pvmGateWarnings == nil {
		c.pvmGateWarnings = map[string]bool{}
	}
	if c.pvmGateWarnings[node] {
		return
	}
	c.pvmGateWarnings[node] = true
	log.Printf("WARNING: refusing to enable cube-node-pvm on existing non-PVM compute node %s: in-place conversion is unsupported; remove cube.tencent.com/allow-pvm-bootstrap if applied by mistake, or migrate sandboxes, retire the node, reinstall the OS, and rejoin with both cube-node=true and allow-pvm-bootstrap=true", node)
}

func (c *controller) finishPVMGatePass() {
	for name := range c.pvmGateWarnings {
		if !c.pvmGateSeen[name] {
			delete(c.pvmGateWarnings, name)
		}
	}
}

func (s settings) workload(name string, node *core.Node) (nodeWorkload, bool) {
	for _, workload := range s.Workloads {
		if workload.Name == name && workload.matches(node) {
			return workload, true
		}
	}
	return nodeWorkload{}, false
}

func (w nodeWorkload) desired(config *core.ConfigMap, options settings, node string) *apps.StatefulSet {
	options.NamePrefix = w.NamePrefix
	template := w.Template.DeepCopy()
	if w.Name == otelComponent {
		for index := range template.Spec.Volumes {
			volume := &template.Spec.Volumes[index]
			if volume.ConfigMap != nil && volume.Name == "config" {
				volume.ConfigMap.Name = collectorConfigName(config)
			}
		}
	}
	set := desiredSet(config, options, template, node)
	if w.Name != cubeNodeComponent {
		delete(set.Annotations, upgradeStrategyKey)
	}
	if w.StorageBackend != "" {
		set.Annotations[storageBackendKey] = w.StorageBackend
	}
	return set
}

func applyTemplate(current, desired *apps.StatefulSet) {
	if stable(current) {
		current.Annotations[lastReadyKey] = current.Annotations[hashKey]
	}
	current.Spec.Template = desired.Spec.Template
	current.Annotations[hashKey] = desired.Annotations[hashKey]
	if backend := desired.Annotations[storageBackendKey]; backend != "" {
		current.Annotations[storageBackendKey] = backend
	}
}

func (c *controller) reconcileAuxiliaries(ctx context.Context, config *core.ConfigMap, options settings, node *core.Node, live nodeSets, provisioning, inScope, canStart bool, stage position) (blocked, started bool, err error) {
	passedCubeNode := beforeCubeNode
	recoveringNode := scaledDown(live[cubeNodeComponent])
	for _, workload := range options.Workloads {
		if workload.Name == cubeNodeComponent {
			passedCubeNode = afterCubeNode
			continue
		}
		if passedCubeNode != stage || !workload.matches(node) {
			continue
		}
		current := live[workload.Name]
		allowChange := provisioning || inScope
		if blocksInPlacePVM(workload.Name, live[cubeNodeComponent], node, options.PVMKernelPattern) {
			if allowChange {
				c.noteInPlacePVMBlock(node.Name)
			}
			continue
		}
		if workload.StorageBackend != "" && !provisioning {
			switch {
			case !stable(live[cubeNodeComponent]) && (current == nil || !stable(current)):
				allowChange = current == nil && allowChange
			case current != nil && recoveringNode:
				allowChange = false
			default:
				continue
			}
		}
		desired := workload.desired(config, options, node.Name)
		if workload.Name == otelComponent && allowChange && (canStart || provisioning) && (current == nil || current.Annotations[hashKey] != desired.Annotations[hashKey]) {
			if err := c.ensureCollectorConfig(ctx, config, desired); err != nil {
				return true, false, err
			}
		}
		if blocked, started, err := c.reconcileAuxiliary(ctx, current, desired, allowChange, canStart || provisioning); blocked || err != nil {
			return blocked, started, err
		}
	}
	for _, component := range retireableComponents(live) {
		if (component == pvmComponent) != (stage == beforeCubeNode) {
			continue
		}
		set := live[component]
		if _, enabled := options.workload(component, node); enabled || set == nil {
			continue
		}
		if options.retireWorkload(component, node, inScope) && canStart {
			return true, true, c.retire(ctx, set, node, "none", options)
		}
	}
	return false, false, nil
}

func retireableComponents(live nodeSets) []string {
	components := []string{pvmComponent, otelComponent}
	for component, set := range live {
		if storageBackend(set) != "" {
			components = append(components, component)
		}
	}
	slices.Sort(components)
	return components
}

func (options settings) retireWorkload(name string, node *core.Node, inScope bool) bool {
	for _, workload := range options.Workloads {
		if workload.Name == name {
			return !workload.matches(node) && (options.DeleteOnUnlabel || node.Annotations[allowDelete] == "true")
		}
	}
	return inScope
}

func scaledDown(set *apps.StatefulSet) bool {
	return set != nil && set.Spec.Replicas != nil && *set.Spec.Replicas == 0
}

func (c *controller) reconcileAuxiliary(ctx context.Context, current, desired *apps.StatefulSet, allowChange, canStart bool) (blocked, started bool, err error) {
	sets := c.client.AppsV1().StatefulSets(c.namespace)
	if current == nil {
		if desired == nil || !allowChange {
			return false, false, nil
		}
		if !canStart {
			return true, false, nil
		}
		_, err := sets.Create(ctx, desired, metav1.CreateOptions{})
		return true, true, err
	}
	if current.DeletionTimestamp != nil {
		return true, false, nil
	}
	if desired != nil && (scaledDown(current) || (allowChange && current.Annotations[hashKey] != desired.Annotations[hashKey])) {
		if !canStart {
			return true, false, nil
		}
		if allowChange {
			applyTemplate(current, desired)
		}
		current.Spec.Replicas = desired.Spec.Replicas
		_, err := sets.Update(ctx, current, metav1.UpdateOptions{})
		return true, true, err
	}
	if !stable(current) {
		return true, false, c.recoverStuckPod(ctx, current)
	}
	return false, false, nil
}

func collectorConfigName(config *core.ConfigMap) string {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(config.Data[collectorConfig])))
	prefix := strings.TrimSuffix(config.Name, "-node-template")
	if len(prefix) > 35 {
		identity := fmt.Sprintf("%x", sha256.Sum256([]byte(prefix)))
		prefix = strings.TrimRight(prefix[:26], "-.") + "-" + identity[:8]
	}
	return prefix + "-node-otelcol-cfg-" + digest[:8]
}

func (c *controller) ensureCollectorConfig(ctx context.Context, config *core.ConfigMap, set *apps.StatefulSet) error {
	_, err := c.client.CoreV1().ConfigMaps(c.namespace).Create(ctx, &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: collectorConfigName(config), Labels: map[string]string{collectorLabel: "true"}, OwnerReferences: set.OwnerReferences},
		Immutable:  ptr.To(true), Data: map[string]string{"otelcol.yaml": config.Data[collectorConfig]},
	}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		current, err := c.client.CoreV1().ConfigMaps(c.namespace).Get(ctx, collectorConfigName(config), metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !metav1.IsControlledBy(current, config) || current.Data["otelcol.yaml"] != config.Data[collectorConfig] {
			return fmt.Errorf("collector ConfigMap %s does not match the desired version", current.Name)
		}
		return nil
	}
	return err
}

func (c *controller) gcCollectorConfigs(ctx context.Context, config *core.ConfigMap, sets []apps.StatefulSet) error {
	configs := c.client.CoreV1().ConfigMaps(c.namespace)
	listed, err := configs.List(ctx, metav1.ListOptions{LabelSelector: collectorLabel + "=true"})
	if err != nil || len(listed.Items) == 0 {
		return err
	}
	used := make(map[string]bool)
	if _, enabled := config.Data[collectorConfig]; enabled {
		used[collectorConfigName(config)] = true
	}
	markUsed := func(spec core.PodSpec) {
		for _, volume := range spec.Volumes {
			if volume.ConfigMap != nil {
				used[volume.ConfigMap.Name] = true
			}
		}
	}
	for _, set := range sets {
		if metav1.IsControlledBy(&set, config) && set.Labels[componentLabel] == otelComponent {
			markUsed(set.Spec.Template.Spec)
		}
	}
	pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: componentLabel + "=" + otelComponent})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		markUsed(pod.Spec)
	}
	for _, candidate := range listed.Items {
		if !used[candidate.Name] && metav1.IsControlledBy(&candidate, config) {
			if err := configs.Delete(ctx, candidate.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &candidate.UID}}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (c *controller) gcCubestorConfigs(ctx context.Context, config *core.ConfigMap, options settings, sets []apps.StatefulSet) error {
	release := config.Labels[instanceLabel]
	if release == "" {
		return nil
	}
	configs := c.client.CoreV1().ConfigMaps(c.namespace)
	selector := labels.SelectorFromSet(labels.Set{cubestorConfigLabel: "true", instanceLabel: release})
	listed, err := configs.List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil || len(listed.Items) == 0 {
		return err
	}
	used := make(map[string]bool)
	markUsed := func(spec core.PodSpec) {
		for _, volume := range spec.Volumes {
			if volume.ConfigMap != nil {
				used[volume.ConfigMap.Name] = true
			}
		}
	}
	for _, workload := range options.Workloads {
		if workload.Name == cubestorComponent || workload.Name == cubeNodeComponent {
			markUsed(workload.Template.Spec)
		}
	}
	for _, set := range sets {
		component := set.Labels[componentLabel]
		if metav1.IsControlledBy(&set, config) && (component == cubestorComponent || component == cubeNodeComponent) {
			markUsed(set.Spec.Template.Spec)
		}
	}
	now := cubestorConfigGCNow()
	var stale []core.ConfigMap
	for _, candidate := range listed.Items {
		if used[candidate.Name] || now.Sub(candidate.CreationTimestamp.Time) < cubestorConfigGCMinAge {
			continue
		}
		stale = append(stale, candidate)
	}
	if len(stale) == 0 {
		return nil
	}
	for _, component := range []string{cubestorComponent, cubeNodeComponent} {
		pods, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: componentLabel + "=" + component})
		if err != nil {
			return err
		}
		for _, pod := range pods.Items {
			markUsed(pod.Spec)
		}
	}
	for _, candidate := range stale {
		if used[candidate.Name] {
			continue
		}
		if err := configs.Delete(ctx, candidate.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &candidate.UID}}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
