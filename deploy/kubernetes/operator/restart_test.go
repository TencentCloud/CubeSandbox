package main

import (
	"context"
	"errors"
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
				objects = append(objects, juice)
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
					live["other-storage"] = &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "other-storage",
						Annotations: map[string]string{storageBackendKey: "s3"}}}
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
