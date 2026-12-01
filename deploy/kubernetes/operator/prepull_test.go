package main

import (
	"context"
	"strings"
	"testing"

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
	const manifest = `{"metadata":{"annotations":{"tke.cloud.tencent.com/vpc-ip-claim-delete-policy":"Never"},"labels":{"app.kubernetes.io/instance":"cube","app.kubernetes.io/component":"cube-node"}},"spec":{"hostPID":true,"serviceAccountName":"runtime","imagePullSecrets":[{"name":"registry"}],"initContainers":[{"name":"cube-netns-gate","image":"GATE_IMAGE","imagePullPolicy":"IfNotPresent"}],"containers":[{"name":"cubelet","image":"GATE_IMAGE"}]}}`
	config := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "config", UID: "template"}, Data: map[string]string{
		"settings.json":     `{"namePrefix":"cube-node","serviceName":"headless","nodeSelector":{"compute":"true"},"maxUnavailable":1}`,
		"pod-template.yaml": strings.ReplaceAll(manifest, "GATE_IMAGE", oldImage),
	}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"compute": "true"}}}
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	pods := client.CoreV1().Pods(config.Namespace)
	nodeName, _ := nodeIdentity(node.Name)
	setName := "cube-node-" + nodeName
	pullName := setName + prepullSuffix
	reconcile := func() {
		t.Helper()
		if err := ctrl.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	update := func(image string) {
		t.Helper()
		config.Data["pod-template.yaml"] = strings.ReplaceAll(manifest, "GATE_IMAGE", image)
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
		if actual := startupGate(&getSet().Spec.Template.Spec).Image; actual != expected {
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
	if !ownsPrepull(set, pod) || metav1.GetControllerOf(pod) != nil || pod.Spec.NodeName != node.Name || pod.Spec.HostNetwork || pod.Spec.HostPID || len(pod.Spec.Volumes) != 0 || pod.Spec.ServiceAccountName != "runtime" || pod.Spec.ImagePullSecrets[0].Name != "registry" || *pod.Spec.AutomountServiceAccountToken || pod.Annotations["tke.cloud.tencent.com/vpc-ip-claim-delete-policy"] != "" {
		t.Fatalf("unexpected pre-pull Pod: %+v", pod)
	}
	container := pod.Spec.Containers[0]
	if container.Image != missingImage || container.ImagePullPolicy != core.PullIfNotPresent || container.Command[0] != "/usr/local/bin/cube-netns-init" || container.Args[0] != "--help" {
		t.Fatalf("unexpected pre-pull container: %+v", container)
	}
	pod.Status = core.PodStatus{Phase: core.PodPending, ContainerStatuses: []core.ContainerStatus{{Name: container.Name, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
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
	reconcile()
	assertImage(newImage)
	reconcile()
	if _, err := pods.Get(ctx, pullName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("completed pre-pull was not cleaned up: %v", err)
	}
}
