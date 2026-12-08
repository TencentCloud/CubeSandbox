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
	"k8s.io/client-go/kubernetes/fake"
)

func TestPrepullBeforeReplacingHealthyPod(t *testing.T) {
	ctx := context.Background()
	const oldImage = "cubelet:old"
	const missingImage = "cubelet:missing"
	const newImage = "cubelet:new"
	const manifest = `{"metadata":{"annotations":{"tke.cloud.tencent.com/vpc-ip-claim-delete-policy":"Never"},"labels":{"app.kubernetes.io/instance":"cube","app.kubernetes.io/component":"cube-node"}},"spec":{"hostPID":true,"serviceAccountName":"runtime","imagePullSecrets":[{"name":"registry"}],"initContainers":[{"name":"cube-net-init","image":"cubelet:unchanged"}],"containers":[{"name":"cubelet","image":"cubelet:unchanged"},{"name":"ops-agent","image":"SIDECAR_IMAGE"}]}}`
	config := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "config", UID: "template"}, Data: map[string]string{
		"settings.json":           `{"workloads":[{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}],"serviceName":"headless","computeNodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"opsEndpoint":"http://ops","masterEndpoint":"http://master","upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}}}`,
		"template-cube-node.yaml": strings.ReplaceAll(manifest, "SIDECAR_IMAGE", oldImage),
	}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"compute": "true"}}}
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	pods := client.CoreV1().Pods(config.Namespace)
	nodeName, _ := nodeIdentity(node.Name)
	setName := "cube-node-" + nodeName
	pullName := setName + prepullSuffix
	strategy := &fakeStrategy{prepareReady: true}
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
	update := func(image string) {
		t.Helper()
		config.Data["template-cube-node.yaml"] = strings.ReplaceAll(manifest, "SIDECAR_IMAGE", image)
		if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	getSet := func() *apps.StatefulSet {
		t.Helper()
		set, err := sets.Get(ctx, setName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	getPull := func() *core.Pod {
		t.Helper()
		pod, err := pods.Get(ctx, pullName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return pod
	}
	assertImage := func(expected string) {
		t.Helper()
		if actual := getSet().Spec.Template.Spec.Containers[1].Image; actual != expected {
			t.Fatalf("StatefulSet has image %s; want %s", actual, expected)
		}
	}
	reconcile()
	set := getSet()
	set.Status = apps.StatefulSetStatus{ObservedGeneration: set.Generation, CurrentRevision: "old", UpdateRevision: "old", ReadyReplicas: 1, UpdatedReplicas: 1}
	if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	update(missingImage)
	reconcile()
	pod := getPull()
	if !ownsPrepull(set, pod) || metav1.GetControllerOf(pod) != nil || pod.Spec.NodeName != node.Name || !pod.Spec.HostNetwork || pod.Spec.HostPID || len(pod.Spec.Volumes) != 0 || pod.Spec.ServiceAccountName != "runtime" || pod.Spec.ImagePullSecrets[0].Name != "registry" || *pod.Spec.AutomountServiceAccountToken || pod.Annotations["tke.cloud.tencent.com/vpc-ip-claim-delete-policy"] != "" || pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds != 300 {
		t.Fatalf("unexpected pre-pull Pod: %+v", pod)
	}
	container := pod.Spec.Containers[0]
	if len(pod.Spec.Containers) != 1 || container.Image != missingImage || container.ImagePullPolicy != core.PullIfNotPresent || container.Command[0] != "/bin/true" {
		t.Fatalf("unexpected pre-pull container: %+v", container)
	}
	pod.Status = core.PodStatus{Phase: core.PodPending, ContainerStatuses: []core.ContainerStatus{{Name: container.Name, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	assertImage(oldImage)
	pod = getPull()
	pod.Status.Phase = core.PodFailed
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if getPull().Status.Phase != core.PodFailed {
		t.Fatal("failed pre-pull must remain available for diagnostics")
	}
	checkWait := func(wantError bool) {
		t.Helper()
		ready, err := ctrl.rolloutStatus(ctx, map[string]string{}, map[string]time.Time{}, time.Now(), false)
		if ready || (err != nil) != wantError || (err != nil && !strings.Contains(err.Error(), "stage=prepull")) {
			t.Fatalf("unexpected rollout status: ready=%t err=%v", ready, err)
		}
	}
	checkWait(true)
	oldHash := getPull().Annotations[hashKey]
	baseSettings := config.Data["settings.json"]
	setRevision := func(revision, image string) {
		t.Helper()
		config.Data["settings.json"] = strings.TrimSuffix(baseSettings, "}") + `,"releaseRevision":` + revision + `}`
		update(image)
	}
	setRevision("2", missingImage)
	checkWait(false)
	reconcile()
	if _, err := pods.Get(ctx, pullName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("old failed pre-pull still present: %v", err)
	}
	reconcile()
	pod = getPull()
	if pod.Annotations[hashKey] != oldHash || pod.Annotations[prepullRevision] != "2" {
		t.Fatalf("pre-pull did not retry the same template: %v", pod.Annotations)
	}
	assertImage(oldImage)
	update(newImage)
	reconcile()
	if _, err := pods.Get(ctx, pullName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("superseded pre-pull still present: %v", err)
	}
	reconcile()
	pod = getPull()
	if pod.Spec.Containers[0].Image != newImage {
		t.Fatal("pre-pull did not pick up the latest template")
	}
	assertImage(oldImage)
	pod.Status.Phase = core.PodSucceeded
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	setRevision("3", newImage)
	reconcile()
	assertImage(newImage)
	reconcile()
	if _, err := pods.Get(ctx, pullName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("completed pre-pull was not cleaned up: %v", err)
	}
}

func TestChangedImages(t *testing.T) {
	current := &core.PodSpec{Containers: []core.Container{{Image: "old"}}}
	desired := &core.PodSpec{
		InitContainers: []core.Container{{Image: "new"}, {Image: "never", ImagePullPolicy: core.PullNever}},
		Containers:     []core.Container{{Image: "new", ImagePullPolicy: core.PullAlways}, {Image: "old", ImagePullPolicy: core.PullAlways}, {Image: "other"}},
	}
	want := []pullTarget{{"new", core.PullAlways}, {"old", core.PullAlways}, {"other", core.PullIfNotPresent}}
	if got := changedImages(current, desired); !slices.Equal(got, want) {
		t.Fatalf("changed images=%v; want %v", got, want)
	}
	long := strings.Repeat("worker-", 8)
	if name := prepullName(long); len(name) > 63 || name == prepullName(long+"b") {
		t.Fatalf("invalid long prepull name %q", name)
	}
}

func TestPrepullIncludesChangedStorageImage(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	config.Data["settings.json"] = `{"workloads":[{"name":"cube-juicefs","namePrefix":"cube-juicefs","nodeSelector":{"compute":"true"},"storageBackend":"jfs"},{"name":"cube-cubestor","namePrefix":"cube-cubestor","nodeSelector":{"compute":"true"},"storageBackend":"cubestor"},{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}],"serviceName":"headless","computeNodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"releaseRevision":1,"opsEndpoint":"http://ops","masterEndpoint":"http://master","upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}}}`
	config.Data["template-cube-juicefs.yaml"] = `{"spec":{"containers":[{"name":"juicefs","image":"juicefs:old"}]}}`
	config.Data["template-cube-cubestor.yaml"] = `{"spec":{"containers":[{"name":"cubestord","image":"cubestord:old"}]}}`
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	pods := client.CoreV1().Pods(config.Namespace)
	strategy := &fakeStrategy{prepareReady: true, finalizeDone: true}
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
	markReady := func(name string) {
		t.Helper()
		set, err := sets.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set.Status = apps.StatefulSetStatus{ObservedGeneration: set.Generation, CurrentRevision: "ready", UpdateRevision: "ready", ReadyReplicas: 1, UpdatedReplicas: 1}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	nodeKey, _ := nodeIdentity(node.Name)
	juiceName := "cube-juicefs-" + nodeKey
	cubestorName := "cube-cubestor-" + nodeKey
	cubeName := "cube-node-" + nodeKey
	for _, name := range []string{juiceName, cubestorName, cubeName} {
		reconcile()
		markReady(name)
	}
	for range 3 {
		reconcile()
	}
	config.Data["template-cube-cubestor.yaml"] = `{"spec":{"containers":[{"name":"cubestord","image":"cubestord:new"}]}}`
	if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	pull, err := pods.Get(ctx, prepullName(cubeName), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var images []string
	for _, container := range pull.Spec.Containers {
		images = append(images, container.Image)
	}
	if !slices.Contains(images, "cubestord:new") || slices.Contains(images, "juicefs:old") {
		t.Fatalf("prepull images = %v; want cubestord:new and not the unchanged juicefs image", images)
	}
	set, err := sets.Get(ctx, cubestorName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if set.Spec.Template.Spec.Containers[0].Image != "cubestord:old" {
		t.Fatal("storage Pod must not be replaced before its image is pre-pulled")
	}
}
