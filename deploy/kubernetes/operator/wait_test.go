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
		"settings.json":           `{"workloads":[{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}],"serviceName":"headless","computeNodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"opsEndpoint":"http://ops","masterEndpoint":"http://master","upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}}}`,
		"template-cube-node.yaml": `{"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"cubelet:old","imagePullPolicy":"Never"}]}}`,
	}}, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"compute": "true"}}}
}

func TestLoadConfigNetworkMode(t *testing.T) {
	for _, test := range []struct {
		name        string
		hostNetwork bool
	}{
		{name: "pod network"},
		{name: "host network", hostNetwork: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, _ := rolloutFixture()
			if test.hostNetwork {
				config.Data["template-cube-node.yaml"] = strings.Replace(config.Data["template-cube-node.yaml"], `"hostPID":true`, `"hostPID":true,"hostNetwork":true`, 1)
			}
			ctrl := &controller{client: fake.NewSimpleClientset(config), namespace: config.Namespace, templateName: config.Name}
			_, options, template, err := ctrl.loadConfig(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if template.Spec.HostNetwork != test.hostNetwork || options.strategy.Name() != pauseResume {
				t.Fatalf("unexpected hostNetwork=%t strategy=%s", template.Spec.HostNetwork, options.strategy.Name())
			}
			policy := options.strategy.(*pauseResumeStrategy).config
			if policy.UploadPolicy != uploadPolicyLocal || policy.UploadTimeoutSeconds != 600 {
				t.Fatalf("unexpected default upload settings: %+v", policy)
			}
		})
	}
}

func TestLoadConfigRejectsInvalidStorageRollout(t *testing.T) {
	const compute = `{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}`
	const storage = `{"name":"cube-juicefs","namePrefix":"cube-juicefs","nodeSelector":{"compute":"true"},"storageBackend":"jfs"}`
	for _, scenario := range []struct{ name, workloads, upload, want string }{
		{name: "compute as storage", workloads: strings.Replace(compute, `"name":`, `"storageBackend":"jfs","name":`, 1), want: "storage workload cube-node"},
		{name: "storage after compute", workloads: compute + "," + storage, want: "storage workload cube-juicefs"},
		{name: "local storage", workloads: strings.Replace(storage, `"jfs"`, `"xfs"`, 1) + "," + compute, want: "storage workload cube-juicefs"},
		{name: "invalid policy", upload: `,"uploadPolicy":"invalid"`, want: "unsupported pause-resume uploadPolicy"},
		{name: "negative timeout", upload: `,"uploadTimeoutSeconds":-1`, want: "positive uploadTimeoutSeconds"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			config, _ := rolloutFixture()
			config.Data["template-cube-juicefs.yaml"] = config.Data["template-cube-node.yaml"]
			if scenario.workloads != "" {
				config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], compute, scenario.workloads, 1)
			}
			config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], `"resumeConcurrency":8`, `"resumeConcurrency":8`+scenario.upload, 1)
			ctrl := &controller{client: fake.NewSimpleClientset(config), namespace: config.Namespace, templateName: config.Name}
			if _, _, _, err := ctrl.loadConfig(context.Background()); err == nil || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("loadConfig error = %v, want %q", err, scenario.want)
			}
		})
	}
}

func TestRolloutStatus(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	baseSettings := strings.TrimSuffix(config.Data["settings.json"], "}")
	config.Data["settings.json"] = baseSettings + `,"releaseRevision":1}`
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
	pull := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: prepullName(set.Name), Namespace: config.Namespace, UID: "pull", Annotations: map[string]string{hashKey: hash, prepullRevision: "1"}, OwnerReferences: pod.OwnerReferences}, Status: core.PodStatus{Phase: core.PodPending, ContainerStatuses: []core.ContainerStatus{{Name: "pull-0", Image: "sidecar:bad", State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ErrImagePull"}}}}}}
	if _, err := pods.Create(ctx, pull, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "prepull")
	now = now.Add(pullFailureGrace)
	assert(false, "image=sidecar:bad", "prepull")
	config.Data["settings.json"] = baseSettings + `,"releaseRevision":2}`
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	clear(failures)
	assert(false, "", "prepull")
	now = now.Add(pullFailureGrace)
	assert(false, "", "prepull")
	set.Annotations[hashKey] = hash
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(true, "", "ready")
	set.Annotations[provisioningKey] = "true"
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assert(false, "", "provisioning")
	delete(set.Annotations, provisioningKey)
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

func TestRolloutStatusBlocksInPlacePVM(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	node.Labels["pvm"] = "true"
	node.Status.NodeInfo.KernelVersion = "6.6.119-49.oc9.x86_64"
	config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], `"workloads":[`, `"pvmKernelPattern":"cubesandbox\\.\\(oc9\\|pvm\\.host\\)","workloads":[{"name":"cube-node-pvm","namePrefix":"cube-node-pvm","nodeSelector":{"compute":"true","pvm":"true"}},`, 1)
	config.Data["template-cube-node-pvm.yaml"] = config.Data["template-cube-node.yaml"]
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	loaded, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set := desiredSet(loaded, options, template, node.Name)
	set.Status = apps.StatefulSetStatus{ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "ready", UpdateRevision: "ready"}
	set.Annotations[lastReadyKey] = set.Annotations[hashKey]
	if _, err := client.AppsV1().StatefulSets(config.Namespace).Create(ctx, set, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", Namespace: config.Namespace, Labels: map[string]string{revisionLabel: "ready"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
	if _, err := client.CoreV1().Pods(config.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	progress := map[string]string{}
	ready, err := ctrl.rolloutStatus(ctx, progress, map[string]time.Time{}, time.Now(), false)
	if err != nil || ready || !strings.Contains(progress[node.Name], "cube-node-pvm=blocked(in-place-pvm-unsupported)") {
		t.Fatalf("ready=%t err=%v progress=%v", ready, err, progress)
	}

	// Out-of-scope frozen node reports skipped and does not fail one-shot check.
	frozenConfig, err := client.CoreV1().ConfigMaps(config.Namespace).Get(ctx, config.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	origSettings := frozenConfig.Data["settings.json"]
	frozenConfig.Data["settings.json"] = strings.TrimSuffix(origSettings, "}") + `,"rollout":{"enabled":false}}`
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, frozenConfig, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ready, err = ctrl.rolloutStatus(ctx, progress, map[string]time.Time{}, time.Now(), true)
	if err != nil || !ready || !strings.Contains(progress[node.Name], "cube-node-pvm=skipped(in-place-pvm-unsupported)") {
		t.Fatalf("frozen non-target node should be skipped: ready=%t err=%v progress=%v", ready, err, progress)
	}
	frozenConfig.Data["settings.json"] = origSettings
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, frozenConfig, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// A node already running a PVM kernel is not blocked.
	current, err := client.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	current.Status.NodeInfo.KernelVersion = "6.6.117-45.16.cubesandbox.oc9.x86_64"
	if _, err := client.CoreV1().Nodes().Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ready, err = ctrl.rolloutStatus(ctx, progress, map[string]time.Time{}, time.Now(), false)
	if err != nil || ready || strings.Contains(progress[node.Name], "blocked(in-place-pvm-unsupported)") {
		t.Fatalf("already-PVM node should not be blocked: ready=%t err=%v progress=%v", ready, err, progress)
	}
}

func TestRolloutStatusAuxiliaryImagePull(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		scope      string
		oldPod     bool
		oldSet     bool
		unobserved bool
		regular    bool
		crash      bool
		wantError  bool
	}{
		{name: "init container", wantError: true},
		{name: "regular container", regular: true, wantError: true},
		{name: "previous Pod revision", oldPod: true},
		{name: "previous template", oldSet: true},
		{name: "unobserved generation", unobserved: true},
		{name: "frozen", scope: `,"rollout":{"enabled":false}`},
		{name: "process crash", crash: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			config, node := rolloutFixture()
			const installer = "cube-node-installer"
			config.Data["settings.json"] = strings.Replace(config.Data["settings.json"], `}}],`, `}},{"name":"cube-node-installer","namePrefix":"installer","nodeSelector":{"compute":"true"}}],`, 1)
			config.Data["settings.json"] = strings.TrimSuffix(config.Data["settings.json"], "}") + scenario.scope + "}"
			config.Data["template-"+installer+".yaml"] = `{"spec":{"containers":[{"name":"installer","image":"installer:bad"}]}}`
			client := fake.NewSimpleClientset(config, node)
			ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
			config, options, _, err := ctrl.loadConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			workload, _ := options.workload(installer, node)
			set := workload.desired(config, options, node.Name)
			set.UID, set.Generation = "installer", 1
			set.Status.ObservedGeneration, set.Status.UpdateRevision = 1, "new"
			if scenario.unobserved {
				set.Status.ObservedGeneration = 0
			}
			if scenario.oldSet {
				set.Annotations[hashKey] = "old"
			}
			pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "install-pod", Namespace: config.Namespace, Labels: map[string]string{revisionLabel: "new"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}}
			if scenario.oldPod {
				pod.Labels[revisionLabel] = "old"
			}
			waiting := &core.ContainerStateWaiting{Reason: "ErrImagePull"}
			if scenario.crash {
				waiting.Reason = "CrashLoopBackOff"
			}
			statuses := []core.ContainerStatus{{Name: "install", Image: "installer:bad", State: core.ContainerState{Waiting: waiting}}}
			if scenario.regular {
				pod.Status.ContainerStatuses = statuses
			} else {
				pod.Status.InitContainerStatuses = statuses
			}
			if _, err := client.AppsV1().StatefulSets(config.Namespace).Create(ctx, set, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := client.CoreV1().Pods(config.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			progress, failures := map[string]string{}, map[string]time.Time{}
			now := time.Now()
			if _, err := ctrl.rolloutStatus(ctx, progress, failures, now, false); err != nil {
				t.Fatalf("first observation must honor grace: %v", err)
			}
			if !scenario.crash {
				waiting.Reason = "ImagePullBackOff"
				if _, err := client.CoreV1().Pods(config.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			_, err = ctrl.rolloutStatus(ctx, progress, failures, now.Add(pullFailureGrace), false)
			if scenario.wantError {
				if err == nil || !strings.Contains(err.Error(), "stage="+installer+" container=install image=installer:bad: ImagePullBackOff") {
					t.Fatalf("expected actionable image error, got %v", err)
				}
			} else if err != nil || len(failures) != 0 {
				t.Fatalf("unexpected image failure: %v, tracked=%v", err, failures)
			}
		})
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
	set.Annotations[provisioningKey] = "true"
	if _, err := sets.Update(ctx, set, metav1.UpdateOptions{}); err != nil {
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
	config.Data["template-cube-node.yaml"] = strings.ReplaceAll(config.Data["template-cube-node.yaml"], "cubelet:old", "cubelet:fixed")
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
