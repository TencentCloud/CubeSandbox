package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEvaluateRolloutScope(t *testing.T) {
	_, first := rolloutFixture()
	first.Labels["ring"] = "canary"
	first.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: "192.0.2.1"}, {Type: core.NodeExternalIP, Address: "192.0.2.2"}}
	second := first.DeepCopy()
	second.Name = "another"
	second.Labels["ring"] = "stable"
	second.Status.Addresses = nil
	disabled := false
	for _, test := range []struct {
		name      string
		options   rolloutOptions
		targets   []string
		unmatched []string
	}{
		{name: "default", targets: []string{first.Name, second.Name}},
		{name: "disabled", options: rolloutOptions{Enabled: &disabled}},
		{name: "intersection", options: rolloutOptions{Nodes: []string{"192.0.2.1", second.Name}, NodeSelector: map[string]string{"ring": "canary"}}, targets: []string{first.Name}},
		{name: "excluded by alternate identity", options: rolloutOptions{Nodes: []string{first.Name}, ExcludeNodes: []string{"192.0.2.1"}}},
		{name: "external IP not matched", options: rolloutOptions{Nodes: []string{first.Name, "192.0.2.2"}}, targets: []string{first.Name}, unmatched: []string{"192.0.2.2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope := evaluateRolloutScope([]core.Node{*first, *second}, test.options)
			if len(scope.TargetNodes) != len(test.targets) || !slices.Equal(scope.UnmatchedRefs, test.unmatched) {
				t.Fatalf("unexpected scope: %+v", scope)
			}
			for _, target := range test.targets {
				if !scope.TargetNodes[target] {
					t.Fatalf("missing target %s", target)
				}
			}
		})
	}
}

func TestReconcileSelectiveRollout(t *testing.T) {
	ctx := context.Background()
	config, first := rolloutFixture()
	second, joining := first.DeepCopy(), first.DeepCopy()
	second.Name, joining.Name = "other", "joining"
	client := fake.NewSimpleClientset(config, first, second, joining)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	strategy := &fakeStrategy{prepareReady: true, prepareDetail: "resuming", finalizeDone: true}
	options.strategy = strategy
	options.UpgradeStrategy.Type = strategy.Name()
	options.MaxUnavailable = 2
	options.Rollout.Nodes = []string{first.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	firstSet, secondSet := desiredSet(config, options, template, first.Name), desiredSet(config, options, template, second.Name)
	for _, set := range []*apps.StatefulSet{firstSet, secondSet} {
		set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "old", UpdateRevision: "old"}
		if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pods := client.CoreV1().Pods(config.Namespace)
	stale := &core.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: prepullName(secondSet.Name), Labels: map[string]string{managedLabel: managedValue, "app.kubernetes.io/component": prepullComponent},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(secondSet, apps.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	if _, err := pods.Create(ctx, stale, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	get := func(node string) *apps.StatefulSet {
		t.Helper()
		set, err := sets.Get(ctx, desiredSet(config, options, template, node).Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	apply := func() {
		t.Helper()
		if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
			t.Fatal(err)
		}
	}
	template.Annotations = map[string]string{"rollout": "canary"}
	for _, invalid := range []rolloutOptions{{Nodes: []string{first.Name, "typo"}}, {NodeSelector: map[string]string{"ring": "absent"}}} {
		options.Rollout = invalid
		apply()
		if len(strategy.prepared) != 0 || get(first.Name).Annotations[hashKey] != firstSet.Annotations[hashKey] {
			t.Fatal("invalid scope started a rollout")
		}
	}
	options.Rollout = rolloutOptions{Nodes: []string{first.Name}}
	apply()
	if !slices.Equal(strategy.prepared, []string{first.Name}) || get(second.Name).Annotations[hashKey] != secondSet.Annotations[hashKey] || get(joining.Name).Spec.Template.Annotations["rollout"] != "canary" {
		t.Fatalf("expected only the target to prepare, the excluded node unchanged, and the new node on the desired template: %v", strategy.prepared)
	}
	if _, err := pods.Get(ctx, stale.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("excluded node's pre-pull Pod was not removed: %v", err)
	}
	secondSet.Annotations[upgradePhaseKey] = "preparing:pausing"
	if _, err := sets.Update(ctx, secondSet, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	options.Rollout = rolloutOptions{Nodes: []string{first.Name, "typo"}}
	template.Annotations["rollout"] = "later"
	apply()
	if !slices.Equal(strategy.aborted, []string{second.Name}) || !slices.Equal(strategy.finalized, []string{first.Name}) {
		t.Fatalf("expected abort of preparation and completion of finalization, got %v and %v", strategy.aborted, strategy.finalized)
	}
	if get(first.Name).Spec.Template.Annotations["rollout"] != "canary" || get(second.Name).Annotations[upgradePhaseKey] != "" {
		t.Fatal("rejecting an invalid scope must finish active work without replacing a Pod")
	}
}

func TestWaitAndCheckSelectiveRollout(t *testing.T) {
	ctx := context.Background()
	config, first := rolloutFixture()
	second := first.DeepCopy()
	second.Name = "other"
	client := fake.NewSimpleClientset(config, first, second)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	baseSettings := strings.TrimSuffix(config.Data["settings.json"], "}")
	configure := func(rollout string) {
		t.Helper()
		config.Data["settings.json"] = baseSettings + `,"rollout":` + rollout + `}`
		if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	configure(`{"nodes":["worker"]}`)
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sets, pods := client.AppsV1().StatefulSets(config.Namespace), client.CoreV1().Pods(config.Namespace)
	firstSet, secondSet := desiredSet(config, options, template, first.Name), desiredSet(config, options, template, second.Name)
	secondSet.Annotations[hashKey] = "previous"
	for _, set := range []*apps.StatefulSet{firstSet, secondSet} {
		set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "current", UpdateRevision: "current"}
		set.UID = types.UID(set.Name)
		if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Labels: map[string]string{revisionLabel: "current"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
		if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(once, want bool, wantError string) {
		t.Helper()
		ready, err := ctrl.rolloutStatus(ctx, map[string]string{}, map[string]time.Time{}, time.Now(), once)
		if ready != want || (wantError == "" && err != nil) || (wantError != "" && (err == nil || !strings.Contains(err.Error(), wantError))) {
			t.Fatalf("once=%t ready=%t err=%v; want ready=%t error=%q", once, ready, err, want, wantError)
		}
	}
	check(false, true, "")
	check(true, true, "")
	if err := pods.Delete(ctx, secondSet.Name+"-0", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	check(false, true, "")
	check(true, false, "")
	oldHash := firstSet.Annotations[hashKey]
	firstSet.Annotations[hashKey] = "old"
	secondSet.Status.ReadyReplicas = 0
	if _, err := sets.Update(ctx, firstSet, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := sets.UpdateStatus(ctx, secondSet, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	progress := map[string]string{}
	if ready, err := ctrl.rolloutStatus(ctx, progress, map[string]time.Time{}, time.Now(), false); ready || err != nil || !strings.Contains(progress[first.Name], "blocked(maxUnavailable=1 occupiedBy=other)") {
		t.Fatalf("expected an explanation for the occupied budget: %t %v %v", ready, err, progress)
	}
	firstSet.Annotations[hashKey] = oldHash
	if _, err := sets.Update(ctx, firstSet, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	configure(`{"enabled":false}`)
	check(false, true, "")
	for _, phase := range []string{"preparing:pausing", "finalizing:resuming"} {
		secondSet.Annotations[upgradePhaseKey] = phase
		if _, err := sets.Update(ctx, secondSet, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		check(false, false, "")
	}
	configure(`{"nodes":["worker","typo"]}`)
	check(false, false, "unmatched rollout.nodes=[typo]")
	check(true, false, "available compute nodes")
	configure(`{"excludeNodes":["worker","other"]}`)
	check(false, false, "targets=0")
}
