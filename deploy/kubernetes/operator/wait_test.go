package main

import (
	"context"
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
		"settings.json":     `{"namePrefix":"cube-node","serviceName":"headless","nodeSelector":{"compute":"true"},"maxUnavailable":1}`,
		"pod-template.yaml": `{"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"cubelet:old","imagePullPolicy":"Never"}]}}`,
	}}, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"compute": "true"}}}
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
	assert(false, "no compute nodes", "")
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
