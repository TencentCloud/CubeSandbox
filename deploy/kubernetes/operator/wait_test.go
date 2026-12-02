package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func rolloutFixture() (*core.ConfigMap, *core.Node) {
	return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "template", UID: "template"}, Data: map[string]string{
		"settings.json":     `{"namePrefix":"cube-node","serviceName":"headless","nodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"upgradeStrategy":{"type":"migrate-tap"}}`,
		"pod-template.yaml": `{"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"cubelet:old","imagePullPolicy":"Never"}]}}`,
	}}, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"compute": "true"}}}
}

func TestLoadConfigNetworkMode(t *testing.T) {
	for _, test := range []struct {
		name        string
		strategy    string
		hostNetwork bool
		wantError   bool
	}{
		{name: "pod network with migrate-tap", strategy: migrateTap},
		{name: "pod network with pause-resume", strategy: pauseResume},
		{name: "host network with pause-resume", strategy: pauseResume, hostNetwork: true},
		{name: "host network rejects migrate-tap", strategy: migrateTap, hostNetwork: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, _ := rolloutFixture()
			if test.strategy == pauseResume {
				config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], `"upgradeStrategy":{"type":"migrate-tap"}`, `"opsEndpoint":"http://ops","masterEndpoint":"http://master","upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}}`, 1)
			}
			if test.hostNetwork {
				config.Data["pod-template.yaml"] = strings.Replace(config.Data["pod-template.yaml"], `"hostPID":true`, `"hostPID":true,"hostNetwork":true`, 1)
			}
			ctrl := &controller{client: fake.NewSimpleClientset(config), namespace: config.Namespace, templateName: config.Name}
			_, options, template, err := ctrl.loadConfig(context.Background())
			if test.wantError {
				if err == nil || !strings.Contains(err.Error(), "host networking requires pause-resume") {
					t.Fatalf("expected a host networking strategy error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if template.Spec.HostNetwork != test.hostNetwork || options.strategy.Name() != test.strategy {
				t.Fatalf("unexpected hostNetwork=%t strategy=%s", template.Spec.HostNetwork, options.strategy.Name())
			}
		})
	}
}

func TestRolloutStatus(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	optionsConfig, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set := desiredSet(optionsConfig, options, template, node.Name)
	set.UID = "set"
	set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "latest", UpdateRevision: "latest"}
	hash := set.Annotations[hashKey]
	set.Annotations[hashKey] = "old"
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: config.Namespace, Labels: map[string]string{revisionLabel: "latest"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
	sets, pods := client.AppsV1().StatefulSets(config.Namespace), client.CoreV1().Pods(config.Namespace)
	progress, failures := map[string]string{}, map[string]time.Time{}
	now := time.Now()
	assert := func(wantReady bool, wantError, wantStage string) {
		t.Helper()
		ready, err := ctrl.rolloutStatus(ctx, progress, failures, now, false)
		if ready != wantReady || (wantError == "" && err != nil) || (wantError != "" && (err == nil || !strings.Contains(err.Error(), wantError))) || (wantStage != "" && !strings.Contains(progress[node.Name], "stage="+wantStage)) {
			t.Fatalf("ready=%t err=%v progress=%v; want %t %q %q", ready, err, progress, wantReady, wantError, wantStage)
		}
	}
	assert(false, "", "creating")
	if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "updating")
	pull := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: prepullName(set.Name), Namespace: config.Namespace, UID: "pull", Annotations: map[string]string{hashKey: hash}, OwnerReferences: pod.OwnerReferences}, Status: core.PodStatus{Phase: core.PodPending, ContainerStatuses: []core.ContainerStatus{{Name: "pull-0", Image: "sidecar:bad", State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ErrImagePull"}}}}}}
	if _, err := pods.Create(ctx, pull, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "prepull")
	now = now.Add(pullFailureGrace)
	assert(false, "image=sidecar:bad", "prepull")
	set.Annotations[hashKey] = hash
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(true, "", "ready")
	set.Annotations[upgradePhaseKey] = "finalizing:resuming"
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "finalizing:resuming")
	if err := client.CoreV1().Nodes().Delete(ctx, node.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "")
	if _, err := ctrl.rolloutStatus(ctx, progress, failures, now, true); err == nil || !strings.Contains(err.Error(), "no compute nodes") {
		t.Fatalf("expected one-shot check to fail without compute nodes, got %v", err)
	}
}

func TestRepairFirstBootAndReplaceOnlyStuckRevision(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets, pods := client.AppsV1().StatefulSets(config.Namespace), client.CoreV1().Pods(config.Namespace)
	reconcile := func() {
		t.Helper()
		if err := ctrl.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	key, _ := nodeIdentity(node.Name)
	set, err := sets.Get(ctx, "cube-node-"+key, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "original", Labels: map[string]string{revisionLabel: "bad"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}}
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	set.Status.UpdateRevision = "bad"
	if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("slow Pod at desired revision must survive: %v", err)
	}
	config.Data["pod-template.yaml"] = strings.ReplaceAll(config.Data["pod-template.yaml"], "cubelet:old", "cubelet:fixed")
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	set, err = sets.Get(ctx, set.Name, metav1.GetOptions{})
	if err != nil || set.Spec.Template.Spec.Containers[0].Image != "cubelet:fixed" {
		t.Fatalf("first boot repair did not apply: %v", err)
	}
	set.Status.UpdateRevision = "fixed"
	if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stuck wrong-revision Pod still present: %v", err)
	}
}

func TestPauseResumeRepairsUnavailablePod(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		currentRevision string
		rollback        bool
		finalizing      bool
	}{
		{name: "first boot before observing a revision"},
		{name: "first boot with an assigned revision", currentRevision: "bad"},
		{name: "rollback without drain state", currentRevision: "fixed", rollback: true},
		{name: "rollback during finalization", currentRevision: "fixed", rollback: true, finalizing: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			config, node := rolloutFixture()
			peer := node.DeepCopy()
			peer.Name = "worker-peer"
			client := fake.NewSimpleClientset(config, node, peer)
			ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
			_, options, template, err := ctrl.loadConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				t.Errorf("repair must not call the lifecycle APIs: %s %s", req.Method, req.URL.Path)
				writer.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			options.OpsEndpoint, options.MasterEndpoint = server.URL, server.URL
			options.UpgradeStrategy = upgradeStrategyConfig{Type: pauseResume, PauseResume: pauseResumeConfig{DrainTimeoutSeconds: 600, PauseConcurrency: 8, ResumeConcurrency: 8}}
			options.strategy, err = newPauseResumeStrategy(ctrl, options)
			if err != nil {
				t.Fatal(err)
			}
			desired := desiredSet(config, options, template, node.Name)
			badTemplate := template.DeepCopy()
			badTemplate.Spec.Containers[0].Image = "cubelet:bad"
			set := desiredSet(config, options, badTemplate, node.Name)
			set.UID, set.Generation = "broken-set", 2
			set.Status = apps.StatefulSetStatus{ObservedGeneration: 2, CurrentRevision: scenario.currentRevision, UpdateRevision: "bad"}
			if scenario.rollback {
				set.Annotations[lastReadyKey] = desired.Annotations[hashKey]
			}
			if scenario.finalizing {
				set.Annotations[upgradePhaseKey] = "finalizing:resuming"
			}
			peerSet := desiredSet(config, options, badTemplate, peer.Name)
			peerSet.Status = apps.StatefulSetStatus{CurrentRevision: "bad", UpdateRevision: "bad", ReadyReplicas: 1, UpdatedReplicas: 1}
			sets, pods := client.AppsV1().StatefulSets(config.Namespace), client.CoreV1().Pods(config.Namespace)
			for _, input := range []*apps.StatefulSet{set, peerSet} {
				if _, err := sets.Create(ctx, input, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "bad-pod", Labels: map[string]string{revisionLabel: "bad"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}}
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			reconcile := func(candidate *core.PodTemplateSpec) {
				t.Helper()
				if err := ctrl.reconcileNodes(ctx, config, options, candidate); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.rollback {
				unverified := template.DeepCopy()
				unverified.Spec.Containers[0].Image = "cubelet:unverified"
				reconcile(unverified)
				unchanged, err := sets.Get(ctx, set.Name, metav1.GetOptions{})
				if err != nil || unchanged.Annotations[hashKey] != set.Annotations[hashKey] {
					t.Fatalf("unverified template replaced the bad revision: %v, %v", unchanged, err)
				}
			}
			reconcile(template)
			updated, err := sets.Get(ctx, set.Name, metav1.GetOptions{})
			if err != nil || updated.Annotations[hashKey] != desired.Annotations[hashKey] || updated.Annotations[upgradePhaseKey] != set.Annotations[upgradePhaseKey] {
				t.Fatalf("repair did not apply the desired template and preserve the phase: %v, %v", updated, err)
			}
			peerAfter, err := sets.Get(ctx, peerSet.Name, metav1.GetOptions{})
			if err != nil || peerAfter.Annotations[hashKey] != peerSet.Annotations[hashKey] || peerAfter.Annotations[upgradePhaseKey] != "" {
				t.Fatalf("healthy peer used an unavailable slot: %v, %v", peerAfter, err)
			}
			updated.Generation++
			if _, err := sets.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			reconcile(template)
			if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); err != nil {
				t.Fatalf("deleted Pod before observing the new revision: %v", err)
			}
			updated.Status.ObservedGeneration = updated.Generation
			updated.Status.UpdateRevision = "fixed"
			if _, err := sets.UpdateStatus(ctx, updated, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			reconcile(template)
			if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("stuck wrong-revision Pod still present: %v", err)
			}
		})
	}
}
