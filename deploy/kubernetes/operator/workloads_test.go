package main

import (
	"context"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestUnifiedNodePipeline(t *testing.T) {
	ctx := context.Background()
	config, green := rolloutFixture()
	green.Name = "green"
	blue := green.DeepCopy()
	blue.Name = "blue"
	client := fake.NewSimpleClientset(config, green, blue)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	strategy := &fakeStrategy{prepareReady: true, finalizeDone: true, prepareDetail: "resuming"}
	options.strategy, options.UpgradeStrategy.Type = strategy, strategy.Name()
	const installer = "cube-node-installer"
	makeWorkload := func(component string) nodeWorkload {
		pod := template.DeepCopy()
		pod.Labels[componentLabel] = component
		return nodeWorkload{Name: component, NamePrefix: component, NodeSelector: options.NodeSelector, Template: *pod}
	}
	options.Workloads = []nodeWorkload{makeWorkload(installer), makeWorkload(juiceComponent), makeWorkload(cubeNodeComponent), makeWorkload(otelComponent)}
	options.Workloads[1].StorageBackend = "jfs"
	sets := client.AppsV1().StatefulSets(config.Namespace)
	markReady := func(set *apps.StatefulSet) {
		t.Helper()
		set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready", ObservedGeneration: set.Generation}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(node, component string) *apps.StatefulSet {
		t.Helper()
		result, err := sets.List(ctx, metav1.ListOptions{LabelSelector: componentLabel + "=" + component})
		if err != nil {
			t.Fatal(err)
		}
		for index := range result.Items {
			if result.Items[index].Annotations[targetNode] == node {
				return &result.Items[index]
			}
		}
		return nil
	}
	reconcile := func() {
		t.Helper()
		if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
			t.Fatal(err)
		}
	}
	options.Rollout.Enabled = ptr.To(false)
	for _, component := range []string{installer, juiceComponent, cubeNodeComponent} {
		reconcile()
		for _, node := range []string{green.Name, blue.Name} {
			if set := lookup(node, component); set != nil {
				markReady(set)
			} else {
				t.Fatalf("frozen rollout did not provision %s on %s", component, node)
			}
			if component != cubeNodeComponent && lookup(node, cubeNodeComponent) != nil {
				t.Fatalf("cube-node was created before %s became ready", component)
			}
		}
	}
	reconcile()
	reconcile()
	for _, node := range []string{green.Name, blue.Name} {
		markReady(lookup(node, otelComponent))
	}
	reconcile()
	oldBlue := lookup(blue.Name, installer).Annotations[hashKey]
	oldGreen := lookup(green.Name, installer).Annotations[hashKey]
	options.Workloads[0].Template.Annotations = map[string]string{"change": "installer"}
	reconcile()
	if lookup(green.Name, installer).Annotations[hashKey] != oldGreen {
		t.Fatal("frozen rollout updated an existing workload")
	}
	options.Rollout = rolloutOptions{Nodes: []string{green.Name}}
	reconcile()
	if lookup(blue.Name, installer).Annotations[hashKey] != oldBlue || lookup(green.Name, installer).Annotations[hashKey] == oldGreen || len(strategy.prepared) != 0 {
		t.Fatal("installer-only canary touched blue or prepared a sandbox pause")
	}

	options.Workloads[1].Template.Annotations = map[string]string{"change": "juice"}
	template.Annotations = map[string]string{"change": "cube-node"}
	oldJuice := lookup(green.Name, juiceComponent).Annotations[hashKey]
	oldCube := lookup(green.Name, cubeNodeComponent).Annotations[hashKey]
	reconcile()
	if lookup(green.Name, cubeNodeComponent).Annotations[upgradePhaseKey] != applyingPhase || lookup(green.Name, juiceComponent).Annotations[hashKey] != oldJuice {
		t.Fatal("the shared pause must commit before the mount is replaced")
	}
	options.Rollout = rolloutOptions{Enabled: ptr.To(false)}
	juice := lookup(green.Name, juiceComponent)
	juice.Status.ReadyReplicas = 0
	if _, err := sets.UpdateStatus(ctx, juice, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if lookup(green.Name, juiceComponent).Annotations[hashKey] == oldJuice || lookup(green.Name, cubeNodeComponent).Annotations[hashKey] != oldCube {
		t.Fatal("committed phase must update JuiceFS before cube-node even if rollout is frozen")
	}
	reconcile()
	if current := lookup(green.Name, cubeNodeComponent); current.Annotations[hashKey] != oldCube || current.Annotations[upgradePhaseKey] != applyingPhase || len(strategy.finalized) != 0 {
		t.Fatal("cube-node must wait for the new JuiceFS pod to become ready")
	}
	markReady(lookup(green.Name, juiceComponent))
	current := lookup(green.Name, cubeNodeComponent)
	current.Status.ReadyReplicas = 0
	if _, err := sets.UpdateStatus(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if lookup(green.Name, cubeNodeComponent).Annotations[hashKey] == oldCube || len(strategy.finalized) != 0 {
		t.Fatal("cube-node must update before finalization")
	}
	reconcile()
	if len(strategy.finalized) != 0 {
		t.Fatal("finalization must wait for the new cube-node pod to become ready")
	}
	markReady(lookup(green.Name, cubeNodeComponent))
	reconcile()
	if !slices.Equal(strategy.prepared, []string{green.Name}) || !slices.Equal(strategy.finalized, []string{green.Name}) {
		t.Fatalf("expected exactly one pause and resume: %v %v", strategy.prepared, strategy.finalized)
	}

	current = lookup(green.Name, cubeNodeComponent)
	current.Annotations[upgradePhaseKey] = applyingPhase
	if _, err := sets.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	juice = lookup(green.Name, juiceComponent)
	juice.Status.ReadyReplicas = 0
	if _, err := sets.UpdateStatus(ctx, juice, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	options.Workloads = slices.Delete(options.Workloads, 1, 2)
	options.Rollout = rolloutOptions{}
	template.Annotations = map[string]string{"change": "disable-juice"}
	reconcile()
	updated := lookup(green.Name, cubeNodeComponent)
	if updated.Annotations[upgradePhaseKey] != finalizingPhase || updated.Annotations[hashKey] == current.Annotations[hashKey] {
		t.Fatal("disabled JuiceFS must not block an already paused node from applying the new cube-node template")
	}
}

func TestUnreadyNodeCanCreateMissingStorage(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	strategy := &fakeStrategy{prepareReady: true}
	options.strategy = strategy
	storage := nodeWorkload{Name: juiceComponent, NamePrefix: juiceComponent, StorageBackend: "jfs", Template: *template.DeepCopy()}
	storage.Template.Labels[componentLabel] = juiceComponent
	options.Workloads = append([]nodeWorkload{storage}, options.Workloads...)
	current := desiredSet(config, options, template, node.Name)
	current.Annotations[lastReadyKey] = current.Annotations[hashKey]
	sets := client.AppsV1().StatefulSets(config.Namespace)
	if _, err := sets.Create(ctx, current, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	template.Spec.Containers[0].Image = "cubelet:new"
	if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
		t.Fatal(err)
	}
	mount, err := sets.Get(ctx, storage.desired(config, options, node.Name).Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mount.UID = "mount"
	if _, err := sets.Update(ctx, mount, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	mount.Status.UpdateRevision = "ready"
	if _, err := sets.UpdateStatus(ctx, mount, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: mount.Name + "-0", Namespace: mount.Namespace,
		Labels: map[string]string{revisionLabel: "old"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(mount, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}}
	pods := client.CoreV1().Pods(mount.Namespace)
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
		t.Fatal(err)
	}
	if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected storage startup recovery to replace the stale Pod: %v", err)
	}
	updated, err := sets.Get(ctx, current.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(strategy.prepared) != 0 || updated.Annotations[hashKey] != current.Annotations[hashKey] || updated.Annotations[upgradePhaseKey] != "" {
		t.Fatal("creating missing storage must not start a cube-node upgrade")
	}
}

func TestStorageChangesOnlyGateBackendsBeingReplaced(t *testing.T) {
	config, node := rolloutFixture()
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	options.Workloads = []nodeWorkload{
		{Name: juiceComponent, NamePrefix: juiceComponent, StorageBackend: "jfs", Template: *template.DeepCopy()},
		{Name: "cube-cubestor", NamePrefix: "cube-cubestor", StorageBackend: "cubestor", Template: *template.DeepCopy()},
	}
	juice := options.Workloads[0].desired(config, options, node.Name)
	juice.Annotations[storageBackendKey] = " JuiceFS "
	other := options.Workloads[1].desired(config, options, node.Name)
	juice.Annotations[hashKey] = "old"
	oldOther := other.DeepCopy()
	oldOther.Annotations[hashKey] = "old"
	for _, scenario := range []struct {
		name     string
		other    *apps.StatefulSet
		stopping []string
	}{
		{name: "only juicefs changes", other: other, stopping: []string{"jfs"}},
		{name: "both change", other: oldOther, stopping: []string{"jfs", "cubestor"}},
		{name: "new storage does not stop", stopping: []string{"jfs"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			live := nodeSets{juiceComponent: juice}
			if scenario.other != nil {
				live["cube-cubestor"] = scenario.other
			}
			desired, changed, stopping := options.storageChanges(config, node, live)
			if !changed || len(desired) != 2 || desired[0].Name != juice.Name || desired[1].Name != other.Name || !slices.Equal(stopping, scenario.stopping) {
				t.Fatalf("unexpected storage plan: changed=%t, workloads=%d, stopping=%v", changed, len(desired), stopping)
			}
		})
	}
}

func TestFinishProvisioningWithNewTemplate(t *testing.T) {
	for _, scope := range []struct {
		name    string
		rollout rolloutOptions
	}{
		{name: "frozen", rollout: rolloutOptions{Enabled: ptr.To(false)}},
		{name: "excluded", rollout: rolloutOptions{Nodes: []string{"selected"}}},
		{name: "selected"},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := context.Background()
			config, node := rolloutFixture()
			selected := node.DeepCopy()
			selected.Name = "selected"
			client := fake.NewSimpleClientset(config, node, selected)
			ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
			_, options, template, err := ctrl.loadConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			old := desiredSet(config, options, template, node.Name)
			old.Annotations[provisioningKey] = "true"
			otel := nodeWorkload{Name: otelComponent, NamePrefix: otelComponent, Template: *template.DeepCopy()}
			otel.Template.Labels[componentLabel] = otelComponent
			options.Workloads = append(options.Workloads, otel)
			options.Rollout = scope.rollout
			strategy := &fakeStrategy{prepareReady: true}
			options.strategy = strategy
			template.Spec.Containers[0].Image = "cubelet:new"
			sets := client.AppsV1().StatefulSets(config.Namespace)
			if _, err := sets.Create(ctx, old, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			reconcile := func() {
				t.Helper()
				if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
					t.Fatal(err)
				}
			}
			markReady := func(name string) {
				t.Helper()
				set, err := sets.Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready"}
				if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			markReady(old.Name)
			reconcile()
			reconcile()
			markReady(otel.desired(config, options, node.Name).Name)
			reconcile()
			current, err := sets.Get(ctx, old.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if current.Annotations[provisioningKey] != "" || current.Annotations[hashKey] != old.Annotations[hashKey] || current.Annotations[lastReadyKey] != old.Annotations[hashKey] || len(strategy.prepared) != 0 {
				t.Fatalf("provisioning did not finish on the admitted template: %v", current.Annotations)
			}
		})
	}
}

func TestRelabeledNodeRestoresWorkloadsOutsideRolloutScope(t *testing.T) {
	for _, scope := range []struct {
		name    string
		rollout rolloutOptions
	}{
		{name: "frozen", rollout: rolloutOptions{Enabled: ptr.To(false)}},
		{name: "excluded", rollout: rolloutOptions{ExcludeNodes: []string{"returning"}}},
	} {
		t.Run(scope.name, func(t *testing.T) {
			ctx := context.Background()
			config, node := rolloutFixture()
			node.Name = "returning"
			other := node.DeepCopy()
			other.Name = "other"
			client := fake.NewSimpleClientset(config, node, other)
			ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
			_, options, template, err := ctrl.loadConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			options.Rollout = scope.rollout
			options.Workloads = nil
			const installer = "cube-node-installer"
			pipeline := []string{installer, juiceComponent, cubeNodeComponent, otelComponent}
			original := make(nodeSets)
			sets := client.AppsV1().StatefulSets(config.Namespace)
			for _, component := range append([]string{pvmComponent, "cube-node-bootstrap"}, pipeline...) {
				pod := template.DeepCopy()
				pod.Labels[componentLabel] = component
				workload := nodeWorkload{Name: component, NamePrefix: component, NodeSelector: options.NodeSelector, Template: *pod}
				if component == juiceComponent {
					workload.StorageBackend = "jfs"
				}
				if component == pvmComponent {
					workload.NodeSelector = map[string]string{"pvm": "true"}
				}
				if component != "cube-node-bootstrap" {
					set := workload.desired(config, options, node.Name)
					set.Spec.Replicas = ptr.To[int32](0)
					set.Annotations[lastReadyKey] = set.Annotations[hashKey]
					original[component] = set
					if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				workload.Template.Spec.Containers[0].Image = "test:new"
				options.Workloads = append(options.Workloads, workload)
			}
			template.Spec.Containers[0].Image = "test:new"
			lookup := func(component string) *apps.StatefulSet {
				t.Helper()
				set, err := sets.Get(ctx, original[component].Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return set
			}
			reconcile := func() {
				t.Helper()
				if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
					t.Fatal(err)
				}
			}
			for index, component := range pipeline {
				reconcile()
				reconcile()
				for _, later := range pipeline[index+1:] {
					if !scaledDown(lookup(later)) {
						t.Fatalf("%s restarted before %s was ready", later, component)
					}
				}
				set := lookup(component)
				old := original[component]
				if ptr.Deref(set.Spec.Replicas, 0) != 1 || !reflect.DeepEqual(set.Spec.Template, old.Spec.Template) || !reflect.DeepEqual(set.Annotations, old.Annotations) {
					t.Fatalf("%s did not restart on its original revision", component)
				}
				set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "old", UpdateRevision: "old", ObservedGeneration: set.Generation}
				if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			missing, err := sets.List(ctx, metav1.ListOptions{LabelSelector: componentLabel + "=cube-node-bootstrap"})
			if err != nil {
				t.Fatal(err)
			}
			for _, set := range missing.Items {
				if set.Annotations[targetNode] == node.Name {
					t.Fatal("an absent workload was recreated outside rollout scope")
				}
			}
			if !scaledDown(lookup(pvmComponent)) {
				t.Fatal("a workload whose selector no longer matches restarted")
			}
		})
	}
}

func TestAuxiliaryCanAdvanceBeforePreviousRolloutConverges(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		oldRevision string
		newRevision string
		observe     int64
		rollback    bool
		allowChange bool
		canStart    bool
	}{
		{name: "recreated old pod is unready", oldRevision: "old", newRevision: "old", observe: 1, allowChange: true, canStart: true},
		{name: "forward fix", oldRevision: "old", newRevision: "bad", observe: 1, allowChange: true, canStart: true},
		{name: "rollback", oldRevision: "old", newRevision: "bad", observe: 1, rollback: true, allowChange: true, canStart: true},
		{name: "unobserved update", oldRevision: "old", newRevision: "old", allowChange: true, canStart: true},
		{name: "excluded", oldRevision: "old", newRevision: "bad", observe: 1, canStart: true},
		{name: "budget exhausted", oldRevision: "old", newRevision: "bad", observe: 1, allowChange: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			current := &apps.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "bootstrap", Namespace: "test", Generation: 1, Annotations: map[string]string{hashKey: "bad", lastReadyKey: "old"}},
				Status:     apps.StatefulSetStatus{CurrentRevision: scenario.oldRevision, UpdateRevision: scenario.newRevision, ObservedGeneration: scenario.observe},
			}
			desired := current.DeepCopy()
			desired.Annotations[hashKey] = "desired"
			if scenario.rollback {
				desired.Annotations[hashKey] = "old"
			}
			client := fake.NewSimpleClientset(current)
			ctrl := &controller{client: client, namespace: current.Namespace}
			blocked, started, err := ctrl.reconcileAuxiliary(ctx, current, desired, scenario.allowChange, scenario.canStart)
			if err != nil || !blocked || started != (scenario.allowChange && scenario.canStart) {
				t.Fatalf("blocked=%t started=%t err=%v", blocked, started, err)
			}
			if started && (current.Annotations[hashKey] != desired.Annotations[hashKey] || current.Annotations[lastReadyKey] != "old") {
				t.Fatalf("incorrect template or last healthy hash: %v", current.Annotations)
			}
		})
	}
}

func TestNodeRunsPVMKernel(t *testing.T) {
	const defaultPattern = `cubesandbox\.\(oc9\|pvm\.host\)`
	const widenedPattern = `cubesandbox\.\(oc9\|oc10\|pvm\.host\)`
	cases := []struct {
		name    string
		kernel  string
		pattern string
		want    bool
	}{
		{name: "oc9 matches default", kernel: "6.6.117-45.16.cubesandbox.oc9.x86_64", pattern: defaultPattern, want: true},
		{name: "pvm.host matches default", kernel: "6.6.117-opencloudos9.cubesandbox.pvm.host-gold", pattern: defaultPattern, want: true},
		{name: "stock kernel does not match default", kernel: "6.6.119-49.oc9.x86_64", pattern: defaultPattern, want: false},
		{name: "oc9 still matches widened pattern", kernel: "6.6.117-45.16.cubesandbox.oc9.x86_64", pattern: widenedPattern, want: true},
		{name: "oc10 matches widened pattern", kernel: "6.6.120-1.cubesandbox.oc10.x86_64", pattern: widenedPattern, want: true},
		{name: "stock kernel does not match widened pattern", kernel: "6.6.119-49.oc9.x86_64", pattern: widenedPattern, want: false},
		{name: "empty pattern", kernel: "6.6.117-45.16.cubesandbox.oc9.x86_64", pattern: "", want: false},
		{name: "empty kernel", kernel: "", pattern: defaultPattern, want: false},
		{name: "invalid pattern fails closed", kernel: "6.6.117-45.16.cubesandbox.oc9.x86_64", pattern: `cubesandbox\(`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := &core.Node{}
			node.Status.NodeInfo.KernelVersion = tc.kernel
			if got := nodeRunsPVMKernel(node, tc.pattern); got != tc.want {
				t.Fatalf("nodeRunsPVMKernel(%q, %q)=%t, want %t", tc.kernel, tc.pattern, got, tc.want)
			}
		})
	}
	if nodeRunsPVMKernel(nil, defaultPattern) {
		t.Fatal("nil node matched a PVM kernel")
	}
}

func TestPVMPreflightTargets(t *testing.T) {
	const pattern = `cubesandbox\.\(oc9\|pvm\.host\)`
	_, green := rolloutFixture()
	green.Name = "green"
	green.Labels["pvm"] = "true"
	green.Labels["ring"] = "green"
	green.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: "192.0.2.1"}}
	green.Status.NodeInfo.KernelVersion = "6.6.117-45.16.cubesandbox.oc9.x86_64"
	blue := green.DeepCopy()
	blue.Name = "blue"
	blue.Labels["ring"] = "blue"
	blue.Status.Addresses = nil
	blue.Status.NodeInfo.KernelVersion = "6.6.119-49.oc9.x86_64"
	newNode := blue.DeepCopy()
	newNode.Name = "new"
	plain := newNode.DeepCopy()
	plain.Name = "plain"
	delete(plain.Labels, "pvm")
	selection := preflightSelection{
		PVM:              map[string]string{"pvm": "true"},
		Rollout:          rolloutOptions{Nodes: []string{"192.0.2.1"}, NodeSelector: map[string]string{"ring": "green"}},
		PVMKernelPattern: pattern,
	}
	existing := map[string]bool{"green": true, "blue": true}
	got, nonPVM, err := selectPVMTargets([]core.Node{*blue, *green, *newNode, *plain}, selection, existing)
	if err != nil || !slices.Equal(got, []string{"node/green", "node/new"}) || len(nonPVM) != 0 {
		t.Fatalf("unexpected PVM targets: %v non-pvm=%v err=%v", got, nonPVM, err)
	}
	green.Status.NodeInfo.KernelVersion = "6.6.119-49.oc9.x86_64"
	_, nonPVM, err = selectPVMTargets([]core.Node{*blue, *green, *newNode, *plain}, selection, existing)
	if err != nil || !slices.Equal(nonPVM, []string{"node/green"}) {
		t.Fatalf("unexpected existing non-PVM targets: %v, %v", nonPVM, err)
	}
}

func TestWritePVMTargetsWritesExistingNonPVMFile(t *testing.T) {
	ctx := context.Background()
	config, stock := rolloutFixture()
	stock.Name = "node-stock"
	stock.Labels["pvm"] = "true"
	stock.Status.NodeInfo.KernelVersion = "6.6.119-49.oc9.x86_64"
	pvmReady := stock.DeepCopy()
	pvmReady.Name = "node-pvm"
	pvmReady.Status.NodeInfo.KernelVersion = "6.6.117-opencloudos9.cubesandbox.pvm.host-gold"
	fresh := stock.DeepCopy()
	fresh.Name = "node-fresh"

	ownerRef := *metav1.NewControllerRef(config, core.SchemeGroupVersion.WithKind("ConfigMap"))
	makeSet := func(name, component, nodeName string, replicas int32) *apps.StatefulSet {
		return &apps.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       config.Namespace,
				Labels:          map[string]string{managedLabel: managedValue, componentLabel: component},
				Annotations:     map[string]string{targetNode: nodeName},
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Spec: apps.StatefulSetSpec{Replicas: ptr.To(replicas)},
		}
	}
	// Even if a scaled-down cube-node-pvm StatefulSet exists on node-stock,
	// writePVMTargets must still classify it as existing-non-pvm by kernel version.
	client := fake.NewSimpleClientset(
		config, stock, pvmReady, fresh,
		makeSet("cube-stock", cubeNodeComponent, stock.Name, 1),
		makeSet("pvm-stock", pvmComponent, stock.Name, 0),
		makeSet("cube-pvm", cubeNodeComponent, pvmReady.Name, 1),
	)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	dir := t.TempDir()
	targetPath := dir + "/target-nodes.txt"
	payload := `{"compute":{"compute":"true"},"pvm":{"compute":"true","pvm":"true"},"rollout":{"enabled":true},"pvmKernelPattern":"cubesandbox\\.\\(oc9\\|pvm\\.host\\)"}`
	if err := ctrl.writePVMTargets(ctx, payload, targetPath); err != nil {
		t.Fatal(err)
	}
	targets, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(targets) != "node/node-fresh\nnode/node-pvm\nnode/node-stock" {
		t.Fatalf("unexpected target-nodes.txt: %q", string(targets))
	}
	nonPVM, err := os.ReadFile(dir + "/existing-non-pvm-nodes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(nonPVM) != "node/node-stock" {
		t.Fatalf("unexpected existing-non-pvm-nodes.txt: %q", string(nonPVM))
	}
}

func TestUnifiedBudgetCountsUnavailableNodes(t *testing.T) {
	ctx := context.Background()
	config, busy := rolloutFixture()
	busy.Name = "busy"
	target := busy.DeepCopy()
	target.Name = "target"
	client := fake.NewSimpleClientset(config, busy, target)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	options.Rollout.Nodes = []string{target.Name}
	makeWorkload := func(name string) nodeWorkload {
		pod := template.DeepCopy()
		pod.Labels[componentLabel] = name
		return nodeWorkload{Name: name, NamePrefix: name, NodeSelector: options.NodeSelector, Template: *pod}
	}
	bootstrap, installer := makeWorkload("cube-node-bootstrap"), makeWorkload("cube-node-installer")
	options.Workloads = append([]nodeWorkload{bootstrap, installer}, options.Workloads...)
	sets := client.AppsV1().StatefulSets(config.Namespace)
	for _, node := range []string{busy.Name, target.Name} {
		for _, workload := range options.Workloads {
			set := workload.desired(config, options, node)
			if node == target.Name || workload.Name == cubeNodeComponent {
				set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready"}
			}
			if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	old := installer.desired(config, options, target.Name)
	options.Workloads[1].Template.Annotations = map[string]string{"revision": "new"}
	for _, budget := range []int{1, 2} {
		options.MaxUnavailable = budget
		if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
			t.Fatal(err)
		}
		updated, err := sets.Get(ctx, old.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if (updated.Annotations[hashKey] == old.Annotations[hashKey]) != (budget == 1) {
			t.Fatalf("expected both unavailable workloads on busy to use only one slot, with budget %d", budget)
		}
	}
}

func TestCubestorConfigGC(t *testing.T) {
	ctx := context.Background()
	config, _ := rolloutFixture()
	config.Labels = map[string]string{instanceLabel: "cube"}
	owner := *metav1.NewControllerRef(config, core.SchemeGroupVersion.WithKind("ConfigMap"))
	volume := func(name string) core.PodSpec {
		return core.PodSpec{Volumes: []core.Volume{{Name: "conf", VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: name}}}}}}
	}
	now := time.Now()
	previousNow := cubestorConfigGCNow
	cubestorConfigGCNow = func() time.Time { return now }
	t.Cleanup(func() { cubestorConfigGCNow = previousNow })
	aged := metav1.NewTime(now.Add(-cubestorConfigGCMinAge - time.Minute))
	young := metav1.NewTime(now.Add(-time.Minute))
	labeled := func(name, instance string, created metav1.Time) *core.ConfigMap {
		return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace, Labels: map[string]string{cubestorConfigLabel: "true", instanceLabel: instance}, CreationTimestamp: created}}
	}
	set := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "cube-node-a", Namespace: config.Namespace, Labels: map[string]string{componentLabel: cubeNodeComponent}, OwnerReferences: []metav1.OwnerReference{owner}}, Spec: apps.StatefulSetSpec{Template: core.PodTemplateSpec{Spec: volume("sts-conf")}}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cube-cubestor-a-0", Namespace: config.Namespace, Labels: map[string]string{componentLabel: cubestorComponent}}, Spec: volume("pod-conf")}
	client := fake.NewSimpleClientset(config, labeled("current-conf", "cube", aged), labeled("sts-conf", "cube", aged), labeled("pod-conf", "cube", aged), labeled("stale-conf", "cube", aged), labeled("fresh-conf", "cube", young), labeled("other-conf", "other", aged), set, pod)
	ctrl := &controller{client: client, namespace: config.Namespace}
	options := settings{Workloads: []nodeWorkload{{Name: cubeNodeComponent, Template: core.PodTemplateSpec{Spec: volume("current-conf")}}}}
	configs := client.CoreV1().ConfigMaps(config.Namespace)
	if err := ctrl.gcCubestorConfigs(ctx, config, options, []apps.StatefulSet{*set}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"current-conf", "sts-conf", "pod-conf", "fresh-conf", "other-conf"} {
		if _, err := configs.Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Fatalf("%s was collected: %v", name, err)
		}
	}
	if _, err := configs.Get(ctx, "stale-conf", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stale config was not collected: %v", err)
	}
	blank := config.DeepCopy()
	blank.Labels = nil
	if _, err := configs.Create(ctx, labeled("unscoped-conf", "cube", aged), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gcCubestorConfigs(ctx, blank, options, []apps.StatefulSet{*set}); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.Get(ctx, "unscoped-conf", metav1.GetOptions{}); err != nil {
		t.Fatalf("missing release label collected a config: %v", err)
	}
	if _, err := configs.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: config.Namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gcCubestorConfigs(ctx, config, options, []apps.StatefulSet{*set}); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.Get(ctx, "plain", metav1.GetOptions{}); err != nil {
		t.Fatalf("unlabeled config was collected: %v", err)
	}
	if err := client.CoreV1().Pods(config.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gcCubestorConfigs(ctx, config, options, []apps.StatefulSet{*set}); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.Get(ctx, "pod-conf", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unreferenced pod config was not collected: %v", err)
	}
}

func TestCollectorConfigRetainsLivePodVersion(t *testing.T) {
	ctx := context.Background()
	config, _ := rolloutFixture()
	client := fake.NewSimpleClientset(config)
	ctrl := &controller{client: client, namespace: config.Namespace}
	configs := client.CoreV1().ConfigMaps(config.Namespace)
	config.Data[collectorConfig] = "old"
	old := collectorConfigName(config)
	set := desiredSet(config, settings{NamePrefix: "collector"}, &core.PodTemplateSpec{}, "node")
	if err := ctrl.ensureCollectorConfig(ctx, config, set); err != nil {
		t.Fatal(err)
	}
	config.Data[collectorConfig] = "new"
	pods := client.CoreV1().Pods(config.Namespace)
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-collector", Labels: map[string]string{componentLabel: otelComponent}}, Spec: core.PodSpec{Volumes: []core.Volume{{Name: "config", VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: old}}}}}}}
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gcCollectorConfigs(ctx, config, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.Get(ctx, old, metav1.GetOptions{}); err != nil {
		t.Fatal("old config collected while a Pod references it", err)
	}
	if err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gcCollectorConfigs(ctx, config, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.Get(ctx, old, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unreferenced config was not collected: %v", err)
	}
}

func TestPVMInPlaceBlock(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	node.Labels["pvm"] = "true"
	node.Status.NodeInfo.KernelVersion = "6.6.119-49.oc9.x86_64"
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	options.PVMKernelPattern = `cubesandbox\.\(oc9\|pvm\.host\)`
	options.strategy = &fakeStrategy{prepareReady: true, finalizeDone: true}
	makeWorkload := func(component string, selector map[string]string) nodeWorkload {
		pod := template.DeepCopy()
		pod.Labels[componentLabel] = component
		return nodeWorkload{Name: component, NamePrefix: component, NodeSelector: selector, Template: *pod}
	}
	cube := options.Workloads[0]
	options.Workloads = []nodeWorkload{
		makeWorkload(pvmComponent, map[string]string{"compute": "true", "pvm": "true"}),
		makeWorkload("cube-node-bootstrap", options.NodeSelector),
		cube,
	}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	nodes := client.CoreV1().Nodes()
	lookup := func(component string) *apps.StatefulSet {
		t.Helper()
		result, err := sets.List(ctx, metav1.ListOptions{LabelSelector: componentLabel + "=" + component})
		if err != nil {
			t.Fatal(err)
		}
		for index := range result.Items {
			if result.Items[index].Annotations[targetNode] == node.Name {
				return &result.Items[index]
			}
		}
		return nil
	}
	reconcile := func() {
		t.Helper()
		if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
			t.Fatal(err)
		}
	}
	markReady := func(component string) {
		t.Helper()
		set := lookup(component)
		if set == nil {
			t.Fatalf("missing %s", component)
		}
		set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready", ObservedGeneration: set.Generation}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	updateNode := func(pvm bool, kernel string, taint *core.Taint) {
		t.Helper()
		current, err := nodes.Get(ctx, node.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if pvm {
			current.Labels["pvm"] = "true"
		} else {
			delete(current.Labels, "pvm")
		}
		current.Status.NodeInfo.KernelVersion = kernel
		current.Spec.Taints = nil
		if taint != nil {
			current.Spec.Taints = []core.Taint{*taint}
		}
		if _, err := nodes.Update(ctx, current, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// New node with both labels keeps automatic PVM-first path.
	reconcile()
	if lookup(pvmComponent) == nil || lookup(cubeNodeComponent) != nil || lookup("cube-node-bootstrap") != nil {
		t.Fatal("a new PVM node must create cube-node-pvm before bootstrap and cube-node")
	}

	// Convert to an existing non-PVM compute node.
	pvm := lookup(pvmComponent)
	if err := sets.Delete(ctx, pvm.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	updateNode(false, "6.6.119-49.oc9.x86_64", nil)
	reconcile()
	markReady("cube-node-bootstrap")
	reconcile()
	if lookup(cubeNodeComponent) == nil {
		t.Fatal("non-PVM node did not create cube-node")
	}
	markReady(cubeNodeComponent)
	cubeHash := lookup(cubeNodeComponent).Annotations[hashKey]

	// Labeling an existing non-PVM node is blocked, even with maintenance taint.
	updateNode(true, "6.6.119-49.oc9.x86_64", nil)
	reconcile()
	reconcile()
	if lookup(pvmComponent) != nil || lookup(cubeNodeComponent).Annotations[hashKey] != cubeHash {
		t.Fatal("labeling an existing non-PVM compute node created PVM or changed cube-node")
	}
	if len(ctrl.pvmGateWarnings) != 1 {
		t.Fatalf("expected one deduped warning, got %d", len(ctrl.pvmGateWarnings))
	}
	maintenance := core.Taint{Key: "cube.tencent.com/pvm-not-ready", Value: "maintenance", Effect: core.TaintEffectNoSchedule}
	updateNode(true, "6.6.119-49.oc9.x86_64", &maintenance)
	reconcile()
	if lookup(pvmComponent) != nil {
		t.Fatal("maintenance taint must not authorize in-place PVM on a non-PVM compute node")
	}

	// Out-of-scope frozen rollout must not emit a misleading warning.
	options.Rollout.Enabled = ptr.To(false)
	reconcile()
	if len(ctrl.pvmGateWarnings) != 0 {
		t.Fatalf("frozen rollout should clear out-of-scope warnings, got %v", ctrl.pvmGateWarnings)
	}
	options.Rollout.Enabled = ptr.To(true)

	// A scaled-down cube-node-pvm StatefulSet on a non-PVM node must not scale up.
	stalePVM := options.Workloads[0].desired(config, options, node.Name)
	stalePVM.Spec.Replicas = ptr.To(int32(0))
	if _, err := sets.Create(ctx, stalePVM, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	gotPVM := lookup(pvmComponent)
	if gotPVM == nil || gotPVM.Spec.Replicas == nil || *gotPVM.Spec.Replicas != 0 {
		t.Fatalf("scaled-down PVM set on non-PVM node unexpectedly scaled up: %+v", gotPVM)
	}

	// An existing node already running a PVM kernel self-heals normally (both scale-up and recreation).
	updateNode(true, "6.6.117-45.16.cubesandbox.oc9.x86_64", nil)
	reconcile()
	gotPVM = lookup(pvmComponent)
	if gotPVM == nil || gotPVM.Spec.Replicas == nil || *gotPVM.Spec.Replicas != 1 {
		t.Fatalf("already-PVM node did not scale up cube-node-pvm: %+v", gotPVM)
	}
	if len(ctrl.pvmGateWarnings) != 0 {
		t.Fatalf("already-PVM node left a gate warning: %v", ctrl.pvmGateWarnings)
	}
	if err := sets.Delete(ctx, gotPVM.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if lookup(pvmComponent) == nil {
		t.Fatal("already-PVM node did not recreate deleted cube-node-pvm")
	}
}

func TestCubestorRollLeavesJuiceFS(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	config.Data["settings.json"] = `{"workloads":[{"name":"cube-juicefs","namePrefix":"cube-juicefs","nodeSelector":{"compute":"true"},"storageBackend":"jfs"},{"name":"cube-cubestor","namePrefix":"cube-cubestor","nodeSelector":{"compute":"true"},"storageBackend":"cubestor"},{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}],"serviceName":"headless","computeNodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"opsEndpoint":"http://ops","masterEndpoint":"http://master","upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}}}`
	config.Data["template-cube-juicefs.yaml"] = `{"metadata":{"annotations":{"generation":"1"}},"spec":{"containers":[{"name":"juicefs","image":"juicefs:old","imagePullPolicy":"Never"}]}}`
	config.Data["template-cube-cubestor.yaml"] = `{"metadata":{"annotations":{"generation":"1"}},"spec":{"containers":[{"name":"cubestord","image":"cubestord:old","imagePullPolicy":"Never"}]}}`
	config.Data["template-cube-node.yaml"] = `{"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"cubelet:old","imagePullPolicy":"Never"}]}}`
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	strategy := &fakeStrategy{prepareReady: true, finalizeDone: true, prepareDetail: "resuming"}
	reconcile := func() {
		t.Helper()
		currentConfig, options, template, err := ctrl.loadConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		options.strategy = strategy
		options.UpgradeStrategy.Type = strategy.Name()
		if err := ctrl.reconcileNodes(ctx, currentConfig, options, template); err != nil {
			t.Fatal(err)
		}
	}
	nodeKey, _ := nodeIdentity(node.Name)
	names := map[string]string{"cube-juicefs": "cube-juicefs-" + nodeKey, "cube-cubestor": "cube-cubestor-" + nodeKey, "cube-node": "cube-node-" + nodeKey}
	markReady := func(component string) {
		t.Helper()
		set, err := sets.Get(ctx, names[component], metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set.Status = apps.StatefulSetStatus{ObservedGeneration: set.Generation, CurrentRevision: "ready", UpdateRevision: "ready", ReadyReplicas: 1, UpdatedReplicas: 1}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(component string) *apps.StatefulSet {
		t.Helper()
		set, err := sets.Get(ctx, names[component], metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	for _, component := range []string{"cube-juicefs", "cube-cubestor", "cube-node"} {
		reconcile()
		markReady(component)
	}
	for range 3 {
		reconcile()
	}
	juiceHash := lookup("cube-juicefs").Annotations[hashKey]
	cubeHash := lookup("cube-node").Annotations[hashKey]
	config.Data["template-cube-cubestor.yaml"] = `{"metadata":{"annotations":{"generation":"2"}},"spec":{"containers":[{"name":"cubestord","image":"cubestord:old","imagePullPolicy":"Never"}]}}`
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if len(strategy.stopping) != 1 || !slices.Equal(strategy.stopping[0], []string{"cubestor"}) {
		t.Fatalf("pause must wait only for the cubestor backend, got %#v", strategy.stopping)
	}
	if lookup("cube-node").Annotations[upgradePhaseKey] != applyingPhase || lookup("cube-juicefs").Annotations[hashKey] != juiceHash || lookup("cube-node").Annotations[hashKey] != cubeHash {
		t.Fatal("a cubestor-only change must pause once and leave juicefs and cube-node templates in place")
	}
	reconcile()
	markReady("cube-cubestor")
	reconcile()
	if lookup("cube-juicefs").Annotations[hashKey] != juiceHash || lookup("cube-node").Annotations[hashKey] != cubeHash {
		t.Fatal("applying the cubestor template must not roll juicefs or cube-node")
	}
	if lookup("cube-cubestor").Annotations[hashKey] == "" || lookup("cube-node").Annotations[upgradePhaseKey] != finalizingPhase {
		t.Fatal("cube-node must wait to resume until the new cubestor pod is ready")
	}
}
