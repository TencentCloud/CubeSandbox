package main

import (
	"context"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeStrategy struct {
	prepareReady, finalizeDone   bool
	prepared, finalized, aborted []string
}

func (*fakeStrategy) Name() string { return migrateTap }

func (s *fakeStrategy) Prepare(_ context.Context, node *core.Node, _, _ *apps.StatefulSet) (bool, string, error) {
	s.prepared = append(s.prepared, node.Name)
	if !s.prepareReady {
		return false, "pausing", nil
	}
	return true, "resuming", nil
}

func (s *fakeStrategy) Finalize(_ context.Context, node *core.Node, _ *apps.StatefulSet) (bool, string, error) {
	s.finalized = append(s.finalized, node.Name)
	return s.finalizeDone, "waiting", nil
}

func (s *fakeStrategy) Abort(_ context.Context, _ *core.Node, set *apps.StatefulSet) error {
	s.aborted = append(s.aborted, set.Annotations[targetNode])
	return nil
}

func TestStrategyRollout(t *testing.T) {
	ctx := context.Background()
	config, first := rolloutFixture()
	second := first.DeepCopy()
	second.Name += "-second"
	client := fake.NewSimpleClientset(config, first, second)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	configs := client.CoreV1().ConfigMaps(config.Namespace)
	strategy := &fakeStrategy{}
	oldTemplate := config.Data["pod-template.yaml"]
	newTemplate := strings.ReplaceAll(oldTemplate, "cubelet:old", "cubelet:new")
	apply := func(template string) {
		t.Helper()
		config.Data["pod-template.yaml"] = template
		if _, err := configs.Update(ctx, config, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func() {
		t.Helper()
		currentConfig, options, template, err := ctrl.loadConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		options.strategy = strategy
		if err := ctrl.reconcileNodes(ctx, currentConfig, options, template); err != nil {
			t.Fatal(err)
		}
	}
	get := func(node *core.Node) *apps.StatefulSet {
		t.Helper()
		key, _ := nodeIdentity(node.Name)
		set, err := sets.Get(ctx, "cube-node-"+key, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	mark := func(node *core.Node, ready bool) {
		t.Helper()
		set := get(node)
		set.Status = apps.StatefulSetStatus{}
		if ready {
			set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "latest", UpdateRevision: "latest"}
		}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	assert := func(node *core.Node, image, phase string) {
		t.Helper()
		set := get(node)
		if set.Annotations[upgradeStrategyKey] != migrateTap || set.Annotations[upgradePhaseKey] != phase || set.Spec.Template.Spec.Containers[0].Image != image {
			t.Fatalf("%s: image=%s annotations=%v", node.Name, set.Spec.Template.Spec.Containers[0].Image, set.Annotations)
		}
	}
	reconcile()
	mark(first, true)
	mark(second, true)
	apply(newTemplate)
	reconcile()
	reconcile()
	assert(first, "cubelet:old", "preparing:pausing")
	assert(second, "cubelet:old", "")
	if len(strategy.prepared) != 2 || strategy.prepared[1] != first.Name {
		t.Fatalf("only the first node may prepare: %v", strategy.prepared)
	}
	apply(oldTemplate)
	reconcile()
	assert(first, "cubelet:old", "")
	if len(strategy.aborted) != 1 || strategy.aborted[0] != first.Name {
		t.Fatalf("expected preparation to abort: %v", strategy.aborted)
	}
	strategy.prepareReady = true
	apply(newTemplate)
	reconcile()
	assert(first, "cubelet:new", "finalizing:resuming")
	mark(first, false)
	reconcile()
	if len(strategy.finalized) != 0 {
		t.Fatalf("finalized before readiness: %v", strategy.finalized)
	}
	mark(first, true)
	reconcile()
	assert(first, "cubelet:new", "finalizing:waiting")
	assert(second, "cubelet:old", "")
	strategy.finalizeDone = true
	reconcile()
	assert(first, "cubelet:new", "")
	reconcile()
	assert(second, "cubelet:new", "finalizing:resuming")
	apply(oldTemplate)
	reconcile()
	if len(strategy.aborted) != 2 || strategy.aborted[1] != second.Name {
		t.Fatalf("expected rollback to abort finalization: %v", strategy.aborted)
	}
}

func TestRejectUnsupportedStrategy(t *testing.T) {
	config, node := rolloutFixture()
	config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], `"maxUnavailable":1`, `"maxUnavailable":1,"upgradeStrategy":{"type":"local-pause-resume"}`, 1)
	ctrl := &controller{client: fake.NewSimpleClientset(config, node), namespace: config.Namespace, templateName: config.Name}
	if err := ctrl.reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "supported: migrate-tap") {
		t.Fatalf("expected unsupported strategy error, got %v", err)
	}
}
