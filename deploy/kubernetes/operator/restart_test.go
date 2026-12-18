package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestRestartWaitsForReplacement(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		juice bool
		phase string
	}{{"compute pre-stop", false, ""}, {"juicefs pre-stop", true, ""},
		{"compute pre-stop during rollout", false, "preparing:pausing"}, {"juicefs pre-stop during rollout", true, "preparing:isolating"}} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{}},
				Status: apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}}
			target := anchor
			var juice *apps.StatefulSet
			objects := []runtime.Object{anchor}
			if scenario.juice {
				juice = anchor.DeepCopy()
				juice.Name, juice.UID = "storage", "juice"
				juice.Annotations[storageBackendKey] = "jfs"
				target = juice
				other := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "other-storage", Namespace: "test", UID: "other", Annotations: map[string]string{storageBackendKey: "cubestor"}}}
				otherPod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other-storage-0", Namespace: "test", UID: "other-pod", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(other, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
				objects = append(objects, juice, other, otherPod)
			}
			pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: target.Name + "-0", Namespace: "test", UID: "old", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(target, apps.SchemeGroupVersion.WithKind("StatefulSet"))}},
				Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			if scenario.phase != "" {
				anchor.Annotations[upgradePhaseKey] = scenario.phase
				anchor.Annotations[upgradeStrategyKey] = pauseResume
			}
			client := fake.NewSimpleClientset(append(objects, pod)...)
			c := &controller{client: client, namespace: "test"}
			strategy := &fakeStrategy{prepareReady: true, finalizeDone: true}
			sets := client.AppsV1().StatefulSets("test")
			pods := client.CoreV1().Pods("test")
			node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
			step := func() {
				t.Helper()
				current, err := sets.Get(ctx, anchor.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30}}}
				live := nodeSets{}
				if juice != nil {
					live[juiceComponent] = juice
					live["other-storage"] = &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "other-storage", Namespace: "test", UID: "other",
						Annotations: map[string]string{storageBackendKey: "cubestor"}}}
				}
				if err := c.reconcileRestart(ctx, options, node, current, live, current.Annotations[restartOperationKey]); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.beginRestart(ctx, anchor, pod); err != nil {
				t.Fatal(err)
			}
			if scenario.phase != "" {
				if anchor.Annotations[upgradePhaseKey] != scenario.phase || anchor.Annotations[upgradeStrategyKey] != pauseResume {
					t.Fatalf("registration replaced the planned preparation: %v", anchor.Annotations)
				}
				waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
				if c.awaitDrain(waitCtx, anchor) {
					t.Fatal("preStop released while the rollout was still preparing")
				}
			}
			step()
			step()
			if len(strategy.prepared) != 1 || len(strategy.finalized) != 0 {
				t.Fatalf("old Pod allowed finalization: %+v", strategy)
			}
			if err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			pod.UID, pod.DeletionTimestamp = types.UID("new"), nil
			pod.Status.Conditions[0].Status = core.ConditionFalse
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			step()
			if len(strategy.finalized) != 0 {
				t.Fatal("unready replacement allowed finalization")
			}
			pod.Status.Conditions[0].Status = core.ConditionTrue
			if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			step()
			current, err := sets.Get(ctx, anchor.Name, metav1.GetOptions{})
			if err != nil || len(strategy.finalized) != 1 || current.Annotations[restartOperationKey] != "" {
				t.Fatalf("restart did not finalize: %v, %+v", err, strategy)
			}
		})
	}
}

func TestRestartMergesTerminatingStorageBackends(t *testing.T) {
	ctx := context.Background()
	readyPod := func(set *apps.StatefulSet, uid types.UID, deleting bool) *core.Pod {
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: "test", UID: uid, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
		if deleting {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}
		return pod
	}
	for _, scenario := range []struct {
		name           string
		target         string
		deleteJuice    bool
		deleteCubestor bool
		omitJuice      bool
		unreadyJuice   bool
		finalize       bool
		want           []string
	}{
		{name: "big pod alone", target: "compute"},
		{name: "big pod while cubestor terminates", target: "compute", deleteCubestor: true, want: []string{"cubestor"}},
		{name: "juicefs while cubestor terminates", target: "storage", deleteJuice: true, deleteCubestor: true, want: []string{"cubestor", "jfs"}},
		{name: "cubestor while juicefs is already gone", target: "cubestor", omitJuice: true, want: []string{"cubestor", "jfs"}},
		{name: "cubestor ignores unready sibling", target: "cubestor", want: []string{"cubestor"}, unreadyJuice: true, finalize: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{}}, Status: apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}}
			juice := anchor.DeepCopy()
			juice.Name, juice.UID = "storage", "juice"
			juice.Annotations = map[string]string{storageBackendKey: "jfs"}
			cubestor := anchor.DeepCopy()
			cubestor.Name, cubestor.UID = "cubestor", "cubestor"
			cubestor.Annotations = map[string]string{storageBackendKey: "cubestor"}
			anchorPod := readyPod(anchor, "anchor-pod", scenario.target == "compute")
			juicePod := readyPod(juice, "juice-pod", scenario.deleteJuice || scenario.target == "storage")
			if scenario.unreadyJuice {
				juicePod.Status.Conditions[0].Status = core.ConditionFalse
			}
			cubestorPod := readyPod(cubestor, "cubestor-pod", scenario.deleteCubestor || scenario.target == "cubestor")
			objects := []runtime.Object{anchor, juice, cubestor, anchorPod, cubestorPod}
			if !scenario.omitJuice {
				objects = append(objects, juicePod)
			}
			client := fake.NewSimpleClientset(objects...)
			c := &controller{client: client, namespace: "test"}
			strategy := &fakeStrategy{prepareReady: true, finalizeDone: true}
			targetPod := anchorPod
			if scenario.target == "storage" {
				targetPod = juicePod
			} else if scenario.target == "cubestor" {
				targetPod = cubestorPod
			}
			if err := c.beginRestart(ctx, anchor, targetPod); err != nil {
				t.Fatal(err)
			}
			current, err := client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30}}}
			live := nodeSets{juiceComponent: juice, cubestorComponent: cubestor}
			if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, current, live, current.Annotations[restartOperationKey]); err != nil {
				t.Fatal(err)
			}
			if len(strategy.stopping) != 1 || !slices.Equal(strategy.stopping[0], scenario.want) {
				t.Fatalf("stopping=%v, want %v", strategy.stopping, scenario.want)
			}
			if !scenario.finalize {
				if len(scenario.want) != 0 && len(strategy.finalized) != 0 {
					t.Fatal("finalized before every storage pod was ready")
				}
				return
			}
			if err := client.CoreV1().Pods("test").Delete(ctx, cubestorPod.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			replacement := readyPod(cubestor, "cubestor-new", false)
			if _, err := client.CoreV1().Pods("test").Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			current, err = client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, current, live, current.Annotations[restartOperationKey]); err != nil {
				t.Fatal(err)
			}
			if len(strategy.finalized) != 1 {
				t.Fatalf("unready unrelated storage blocked finalize: %+v", strategy)
			}
		})
	}
}

func TestExternalRestartReleasesDrainAfterConfiguredTimeout(t *testing.T) {
	ctx := context.Background()
	anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", Annotations: map[string]string{
		upgradePhaseKey: "preparing:pausing",
	}}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "compute-0", Namespace: "test", UID: "old"}}
	client := fake.NewSimpleClientset(anchor, pod)
	c := &controller{client: client, namespace: "test"}
	anchor.Annotations[restartOperationKey] = `{"target":"compute-0","originPodUID":"old","started":"2020-01-01T00:00:00Z"}`
	strategy := &fakeStrategy{}
	options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 1}}}
	err := c.reconcileRestart(ctx, options, &core.Node{}, anchor, nil, anchor.Annotations[restartOperationKey])
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err != nil || len(strategy.prepared) != 0 || !c.awaitDrain(waitCtx, anchor) {
		t.Fatalf("expired drain did not release: prepare calls=%d, err=%v", len(strategy.prepared), err)
	}
}

func TestRestartUploadBudgetOutlivesDrainTimeout(t *testing.T) {
	ctx := context.Background()
	anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{
		upgradePhaseKey: "preparing:pausing",
	}}, Status: apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}}
	juice := anchor.DeepCopy()
	juice.Name, juice.UID = "storage", "juice"
	juice.Annotations = map[string]string{storageBackendKey: "jfs"}
	now := metav1.Now()
	anchorPod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "compute-0", Namespace: "test", UID: "old", DeletionTimestamp: &now, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(anchor, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
	juicePod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "storage-0", Namespace: "test", UID: "juice-pod", DeletionTimestamp: &now, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(juice, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
	client := fake.NewSimpleClientset(anchor, juice, anchorPod, juicePod)
	c := &controller{client: client, namespace: "test"}
	strategy := &fakeStrategy{}
	options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30, UploadTimeoutSeconds: 600}}}
	started := time.Now().Add(-31 * time.Second).UTC().Format(time.RFC3339)
	anchor.Annotations[restartOperationKey] = `{"target":"compute-0","originPodUID":"old","started":"` + started + `"}`
	if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, anchor, nodeSets{juiceComponent: juice}, anchor.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	current, err := client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current.Annotations[upgradePhaseKey] == finalizingPhase || len(strategy.stopping) != 1 || !slices.Equal(strategy.stopping[0], []string{"jfs"}) {
		t.Fatalf("upload budget released early: phase=%s stopping=%v", current.Annotations[upgradePhaseKey], strategy.stopping)
	}
	anchor.Annotations[restartOperationKey] = `{"target":"compute-0","originPodUID":"old","started":"2020-01-01T00:00:00Z"}`
	strategy.stopping = nil
	if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, current, nodeSets{juiceComponent: juice}, anchor.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	current, err = client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current.Annotations[upgradePhaseKey] != finalizingPhase || len(strategy.stopping) != 0 {
		t.Fatalf("combined budget did not release: phase=%s stopping=%v", current.Annotations[upgradePhaseKey], strategy.stopping)
	}
}

func TestPVMGateTaintMergesEveryStorageBackend(t *testing.T) {
	ctx := context.Background()
	anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{}}, Status: apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}}
	juice := anchor.DeepCopy()
	juice.Name, juice.UID = "storage", "juice"
	juice.Annotations = map[string]string{storageBackendKey: "jfs"}
	cubestor := anchor.DeepCopy()
	cubestor.Name, cubestor.UID = "cubestor", "cubestor"
	cubestor.Annotations = map[string]string{storageBackendKey: "cubestor"}
	ready := func(set *apps.StatefulSet, uid types.UID, deleting bool) *core.Pod {
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: "test", UID: uid, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
		if deleting {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}
		return pod
	}
	anchorPod := ready(anchor, "anchor-pod", true)
	client := fake.NewSimpleClientset(anchor, juice, cubestor, anchorPod, ready(juice, "juice-pod", false), ready(cubestor, "cubestor-pod", false))
	c := &controller{client: client, namespace: "test"}
	if err := c.beginRestart(ctx, anchor, anchorPod); err != nil {
		t.Fatal(err)
	}
	current, err := client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	strategy := &fakeStrategy{}
	options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30, UploadTimeoutSeconds: 600}}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}, Spec: core.NodeSpec{Taints: []core.Taint{{Key: pvmNotReadyTaintKey, Value: "true", Effect: core.TaintEffectNoSchedule}}}}
	live := nodeSets{juiceComponent: juice, cubestorComponent: cubestor}
	if err := c.reconcileRestart(ctx, options, node, current, live, current.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	if len(strategy.stopping) != 1 || !slices.Equal(strategy.stopping[0], []string{"cubestor", "jfs"}) {
		t.Fatalf("pvm taint did not merge storage backends: %v", strategy.stopping)
	}
	if current.Annotations[upgradePhaseKey] == finalizingPhase {
		t.Fatal("merged storage was finalized before pause and upload")
	}
}

func TestUploadPolicyExtendsDeadlineWithoutStoppingStorage(t *testing.T) {
	ctx := context.Background()
	anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{
		upgradePhaseKey: "preparing:pausing",
	}}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "compute-0", Namespace: "test", UID: "old"}}
	client := fake.NewSimpleClientset(anchor, pod)
	c := &controller{client: client, namespace: "test"}
	strategy := &fakeStrategy{}
	options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30, UploadPolicy: uploadPolicyUpload}}}
	anchor.Annotations[restartOperationKey] = `{"target":"compute-0","originPodUID":"old","started":"` + time.Now().Add(-601*time.Second).UTC().Format(time.RFC3339) + `"}`
	if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, anchor, nil, anchor.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	current, err := client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current.Annotations[upgradePhaseKey] == finalizingPhase || len(strategy.stopping) != 1 || len(strategy.stopping[0]) != 0 {
		t.Fatalf("upload policy released at the drain timeout: phase=%s stopping=%v", current.Annotations[upgradePhaseKey], strategy.stopping)
	}
	anchor.Annotations[restartOperationKey] = `{"target":"compute-0","originPodUID":"old","started":"` + time.Now().Add(-700*time.Second).UTC().Format(time.RFC3339) + `"}`
	if err := c.reconcileRestart(ctx, options, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, current, nil, anchor.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	current, err = client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current.Annotations[upgradePhaseKey] != finalizingPhase {
		t.Fatalf("combined budget stayed open: phase=%s", current.Annotations[upgradePhaseKey])
	}
}

func TestPVMTaintIsObservedOnLaterPrepare(t *testing.T) {
	ctx := context.Background()
	anchor := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "anchor", Annotations: map[string]string{}}, Status: apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}}
	juice := anchor.DeepCopy()
	juice.Name, juice.UID = "storage", "juice"
	juice.Annotations = map[string]string{storageBackendKey: "jfs"}
	cubestor := anchor.DeepCopy()
	cubestor.Name, cubestor.UID = "cubestor", "cubestor"
	cubestor.Annotations = map[string]string{storageBackendKey: "cubestor"}
	zero := int32(0)
	retired := cubestor.DeepCopy()
	retired.Name, retired.UID = "retired", "retired"
	retired.Annotations = map[string]string{storageBackendKey: "cubestor"}
	retired.Spec.Replicas = &zero
	pod := func(set *apps.StatefulSet, uid types.UID, deleting bool) *core.Pod {
		item := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: "test", UID: uid, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
		if deleting {
			now := metav1.Now()
			item.DeletionTimestamp = &now
		}
		return item
	}
	anchorPod := pod(anchor, "anchor-pod", true)
	client := fake.NewSimpleClientset(anchor, juice, cubestor, retired, anchorPod, pod(juice, "juice-pod", false), pod(cubestor, "cubestor-pod", false))
	c := &controller{client: client, namespace: "test"}
	if err := c.beginRestart(ctx, anchor, anchorPod); err != nil {
		t.Fatal(err)
	}
	current, err := client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	strategy := &fakeStrategy{}
	options := settings{strategy: strategy, UpgradeStrategy: upgradeStrategyConfig{PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 30, UploadTimeoutSeconds: 600}}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	live := nodeSets{juiceComponent: juice, cubestorComponent: cubestor, "retired": retired}
	if err := c.reconcileRestart(ctx, options, node, current, live, current.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	if len(strategy.stopping) != 1 || len(strategy.stopping[0]) != 0 {
		t.Fatalf("untainted prepare included storage: %v", strategy.stopping)
	}
	current, err = client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Spec.Taints = []core.Taint{{Key: pvmNotReadyTaintKey, Value: "maintenance", Effect: core.TaintEffectNoSchedule}}
	if err := c.reconcileRestart(ctx, options, node, current, live, current.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	if len(strategy.stopping) != 2 || !slices.Equal(strategy.stopping[1], []string{"cubestor", "jfs"}) {
		t.Fatalf("taint added during pause did not merge live storage: %v", strategy.stopping)
	}
	current, err = client.AppsV1().StatefulSets("test").Get(ctx, anchor.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current.Annotations[upgradePhaseKey] = finalizingPhase
	calls := len(strategy.stopping)
	if err := c.reconcileRestart(ctx, options, node, current, live, current.Annotations[restartOperationKey]); err != nil {
		t.Fatal(err)
	}
	if len(strategy.stopping) != calls {
		t.Fatalf("taint after finalize reentered pause: %v", strategy.stopping)
	}
}

func TestDisruptionBudgetFollowsStatefulSet(t *testing.T) {
	ctx := context.Background()
	set := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "test", UID: "owner"},
		Spec: apps.StatefulSetSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{nodeKey: "worker"}}}}
	client := fake.NewSimpleClientset(set)
	c := &controller{client: client, namespace: "test"}
	if err := c.reconcilePDB(ctx, set); err != nil {
		t.Fatal(err)
	}
	pdbs := client.PolicyV1().PodDisruptionBudgets("test")
	pdb, err := pdbs.Get(ctx, set.Name, metav1.GetOptions{})
	if err != nil || !metav1.IsControlledBy(pdb, set) || pdb.Spec.MinAvailable.IntValue() != 1 || pdb.Spec.Selector.MatchLabels[nodeKey] != "worker" {
		t.Fatalf("unexpected disruption budget: %v, %v", pdb, err)
	}
	set.Spec.Replicas = ptr.To[int32](0)
	if err := c.reconcilePDB(ctx, set); err != nil {
		t.Fatal(err)
	}
	if _, err := pdbs.Get(ctx, set.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("retired StatefulSet left a disruption budget: %v", err)
	}
}

func TestPreStopTokenIsBoundToNodeAndPod(t *testing.T) {
	ctx := context.Background()
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cube-node-0", Namespace: "test", UID: "pod-id"}, Spec: core.PodSpec{NodeName: "node-a", ServiceAccountName: "cube-node"}}
	client := fake.NewSimpleClientset(pod)
	uid := "pod-id"
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		review := action.(clienttesting.CreateAction).GetObject().(*auth.TokenReview)
		if len(review.Spec.Audiences) != 1 || review.Spec.Audiences[0] != preStopAudience {
			t.Fatalf("wrong TokenReview audience: %v", review.Spec.Audiences)
		}
		review.Status = auth.TokenReviewStatus{Authenticated: true, User: auth.UserInfo{
			Username: "system:serviceaccount:test:cube-node",
			Extra:    map[string]auth.ExtraValue{"authentication.kubernetes.io/pod-name": {pod.Name}, "authentication.kubernetes.io/pod-uid": {uid}},
		}}
		return true, review, nil
	})
	c := &controller{client: client, namespace: "test"}
	for _, scenario := range []struct {
		node, uid string
		wantErr   error
	}{{"node-a", "pod-id", nil}, {"node-b", "pod-id", errPreStopCaller}, {"node-a", "old-pod-id", errPreStopCaller}} {
		uid = scenario.uid
		client.ClearActions()
		caller, err := c.authenticatePreStop(ctx, scenario.node, "token")
		if err != nil {
			t.Fatal(err)
		}
		if set, _, err := c.registerPreStop(ctx, caller); set != nil || !errors.Is(err, scenario.wantErr) {
			t.Fatalf("register %s/%s: set=%v err=%v", scenario.node, scenario.uid, set, err)
		}
		actions := client.Actions()
		if len(actions) != 2 || !actions[1].Matches("get", "pods") {
			t.Fatalf("expected token review and one Pod lookup: %v", actions)
		}
	}
}
