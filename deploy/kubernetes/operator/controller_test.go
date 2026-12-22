package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestReconcileRolloutAndRetirement(t *testing.T) {
	ctx := context.Background()
	ops := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/delete-check"):
			_ = json.NewEncoder(w).Encode(map[string]any{"isolated": true, "can_delete": true})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/internal/v1/nodes/"):
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ops.Close()
	config := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "config", UID: "template"}, Data: map[string]string{
		"settings.json":           fmt.Sprintf(`{"workloads":[{"name":"cube-node","namePrefix":"cube-node","nodeSelector":{"compute":"true"}}],"serviceName":"headless","computeNodeSelector":{"compute":"true"},"maxUnavailable":1,"prepullTimeoutSeconds":300,"opsEndpoint":%q,"masterEndpoint":%q,"upgradeStrategy":{"type":"pause-resume","pauseResume":{"drainTimeoutSeconds":600,"pauseConcurrency":8,"resumeConcurrency":8}},"deleteOnUnlabel":true,"ipClaimCleanup":"tke-vpcipclaim"}`, ops.URL, ops.URL),
		"template-cube-node.yaml": `{"metadata":{"labels":{"app.kubernetes.io/instance":"cube","app.kubernetes.io/component":"cube-node"}},"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"old","imagePullPolicy":"Never"}]}}`,
	}}
	first := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"compute": "true"}}}
	second := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{"compute": "true"}}, Spec: core.NodeSpec{Unschedulable: true}, Status: core.NodeStatus{Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}}}
	client := fake.NewSimpleClientset(config, first, second)
	claims := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	ctrl := &controller{client: client, dynamic: claims, namespace: config.Namespace, templateName: config.Name}
	sets := client.AppsV1().StatefulSets(config.Namespace)
	firstKey, _ := nodeIdentity(first.Name)
	secondKey, _ := nodeIdentity(second.Name)
	firstName, secondName := "cube-node-"+firstKey, "cube-node-"+secondKey
	strategy := &fakeStrategy{prepareReady: true}
	runReconcile := func() error {
		currentConfig, options, template, err := ctrl.loadConfig(ctx)
		if err != nil {
			return err
		}
		options.strategy = strategy
		options.UpgradeStrategy.Type = strategy.Name()
		return ctrl.reconcileNodes(ctx, currentConfig, options, template)
	}
	reconcile := func() {
		t.Helper()
		if err := runReconcile(); err != nil {
			t.Fatal(err)
		}
	}
	get := func(name string) *apps.StatefulSet {
		t.Helper()
		set, err := sets.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	ready := func(set *apps.StatefulSet, revision string) {
		t.Helper()
		set.Status = apps.StatefulSetStatus{ObservedGeneration: set.Generation, CurrentRevision: revision, UpdateRevision: revision, ReadyReplicas: 1, UpdatedReplicas: 1}
		if _, err := sets.UpdateStatus(ctx, set, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	setTemplate := func(image string) {
		t.Helper()
		config.Data["template-cube-node.yaml"] = `{"metadata":{"labels":{"app.kubernetes.io/instance":"cube","app.kubernetes.io/component":"cube-node"}},"spec":{"hostPID":true,"containers":[{"name":"cubelet","image":"` + image + `","imagePullPolicy":"Never"}]}}`
		if _, err := client.CoreV1().ConfigMaps(config.Namespace).Update(ctx, config, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	for name, node := range map[string]string{firstName: first.Name, secondName: second.Name} {
		set := get(name)
		pod := set.Spec.Template.Spec
		terms := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if !metav1.IsControlledBy(set, config) || pod.NodeName != "" || terms[0].MatchFields[0].Values[0] != node || *set.Spec.Replicas != 1 {
			t.Fatalf("%s not bound to %s through scheduler", name, node)
		}
		ready(set, "old")
	}
	setTemplate("new")
	reconcile()
	updating := get(firstName)
	if updating.Spec.Template.Spec.Containers[0].Image != "new" || get(secondName).Spec.Template.Spec.Containers[0].Image != "old" {
		t.Fatal("rollout did not advance exactly one node")
	}
	updating.Status.UpdateRevision = "new"
	updating.Status.ReadyReplicas = 0
	if _, err := sets.UpdateStatus(ctx, updating, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if get(secondName).Spec.Template.Spec.Containers[0].Image != "old" {
		t.Fatal("advanced before the first node finished")
	}
	setTemplate("unverified")
	reconcile()
	if get(firstName).Spec.Template.Spec.Containers[0].Image != "new" || get(secondName).Spec.Template.Spec.Containers[0].Image != "old" {
		t.Fatal("unverified template bypassed the unavailable budget")
	}
	setTemplate("old")
	reconcile()
	if get(firstName).Spec.Template.Spec.Containers[0].Image != "old" || get(secondName).Spec.Template.Spec.Containers[0].Image != "old" {
		t.Fatal("rollback did not restore only the failing node")
	}
	ready(get(firstName), "old")
	setTemplate("new")
	reconcile()
	ready(get(firstName), "new")
	reconcile()
	if get(secondName).Spec.Template.Spec.Containers[0].Image != "new" {
		t.Fatal("rollout did not advance after the first node finished")
	}
	podName := secondName + "-0"
	pods := client.CoreV1().Pods(config.Namespace)
	if _, err := pods.Create(ctx, &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	claim := &unstructured.Unstructured{Object: map[string]any{"apiVersion": claimResource.GroupVersion().String(), "kind": "VpcIPClaim", "metadata": map[string]any{"name": podName, "namespace": config.Namespace}}}
	vpc := claims.Resource(claimResource).Namespace(config.Namespace)
	if _, err := vpc.Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	second.Labels = nil
	if _, err := client.CoreV1().Nodes().Update(ctx, second, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile()
	if *get(secondName).Spec.Replicas != 0 {
		t.Fatal("retiring StatefulSet has not scaled to zero")
	}
	if _, err := vpc.Get(ctx, podName, metav1.GetOptions{}); err != nil {
		t.Fatalf("claim was removed before Pod stopped: %v", err)
	}
	if err := pods.Delete(ctx, podName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	second.Status.Conditions[0].Status = core.ConditionUnknown
	if _, err := client.CoreV1().Nodes().UpdateStatus(ctx, second, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if _, err := vpc.Get(ctx, podName, metav1.GetOptions{}); err != nil {
		t.Fatalf("claim was removed while the node was unreachable: %v", err)
	}
	if err := client.CoreV1().Nodes().Delete(ctx, second.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if _, err := vpc.Get(ctx, podName, metav1.GetOptions{}); err != nil {
		t.Fatalf("claim was removed while the node was missing: %v", err)
	}
	if *get(secondName).Spec.Replicas != 0 {
		t.Fatal("missing node did not remain scaled down")
	}
	second.Status.Conditions[0].Status = core.ConditionTrue
	if _, err := client.CoreV1().Nodes().Create(ctx, second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ready(get(firstName), "new")
	setTemplate("fixed")
	claimDown := true
	claims.PrependReactor("delete", "vpcipclaims", func(clienttesting.Action) (bool, runtime.Object, error) {
		if claimDown {
			return true, nil, errors.New("claim API offline")
		}
		return false, nil, nil
	})
	if err := runReconcile(); err == nil || !strings.Contains(err.Error(), "claim API offline") {
		t.Fatalf("expected retirement error, got %v", err)
	}
	if get(firstName).Spec.Template.Spec.Containers[0].Image != "fixed" {
		t.Fatal("other node rollout was blocked by retirement")
	}
	claimDown = false
	reconcile()
	if _, err := vpc.Get(ctx, podName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("claim not removed: %v", err)
	}
	if _, err := sets.Get(ctx, secondName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("StatefulSet not removed: %v", err)
	}
	get(firstName)
}

func TestDesiredSetNameFitsControllerRevisionLabel(t *testing.T) {
	config, _ := rolloutFixture()
	client := fake.NewSimpleClientset(config)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	nodes := []string{
		"worker",
		"ip-10-10-17-54.ap-southeast-3.compute.internal",
		strings.Repeat("m", 64),
		"IP-203-0-113-7." + strings.Repeat("z", 64) + ".compute.internal",
	}
	seen := make(map[string]string)
	for _, prefix := range []string{options.NamePrefix, "cube-node-prod-a1", "cube-poc-node-bootstrap", strings.Repeat("long-prefix-", 10)} {
		for _, node := range nodes {
			options.NamePrefix = prefix
			set := desiredSet(config, options, template, node)
			key, _ := nodeIdentity(node)
			if !strings.HasSuffix(set.Name, "-"+key) {
				t.Fatalf("prefix %q node %q: name %q does not keep the node identity %q", prefix, node, set.Name, key)
			}
			// The StatefulSet controller stamps Pods with controller-revision-hash=<set name>-<revision>;
			// with the revision suffix up to 10 bytes the set name must stay within maxSetNameBytes.
			if len(set.Name) > maxSetNameBytes {
				t.Fatalf("prefix %q node %q: StatefulSet name is %d bytes, over the %d-byte budget for the controller-revision-hash Pod label", prefix, node, len(set.Name), maxSetNameBytes)
			}
			if len(prefix)+1+len(key) <= maxSetNameBytes && set.Name != prefix+"-"+key {
				t.Fatalf("prefix %q node %q: name within budget must stay %q, got %q", prefix, node, prefix+"-"+key, set.Name)
			}
			if other, collision := seen[set.Name]; collision && other != prefix {
				t.Fatalf("prefixes %q and %q collide on name %q", other, prefix, set.Name)
			}
			seen[set.Name] = prefix
			if again := desiredSet(config, options, template, node).Name; again != set.Name {
				t.Fatalf("prefix %q node %q: name is not stable: %q then %q", prefix, node, set.Name, again)
			}
		}
	}
}

func TestReconcileReplacesUnreadyStaleStatefulSet(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	node.Name = "ip-10-10-17-54.ap-southeast-3.compute.internal"
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	options.NamePrefix = "cube-node-prod-a1"
	sets := client.AppsV1().StatefulSets(config.Namespace)
	desired := desiredSet(config, options, template, node.Name)
	key, _ := nodeIdentity(node.Name)
	stale := desired.DeepCopy()
	stale.Name = options.NamePrefix + "-" + key
	stale.UID = "stale"
	if _, err := sets.Create(ctx, stale, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
		t.Fatal(err)
	}
	if _, err := sets.Get(ctx, stale.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("stale StatefulSet %s was not deleted: %v", stale.Name, err)
	}
	if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
		t.Fatal(err)
	}
	if _, err := sets.Get(ctx, desired.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("replacement StatefulSet %s was not created: %v", desired.Name, err)
	}
}

func TestReconcileKeepsReadyStatefulSetWithDifferentName(t *testing.T) {
	ctx := context.Background()
	config, node := rolloutFixture()
	node.Name = "ip-10-10-17-54.ap-southeast-3.compute.internal"
	client := fake.NewSimpleClientset(config, node)
	ctrl := &controller{client: client, namespace: config.Namespace, templateName: config.Name}
	_, options, template, err := ctrl.loadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	options.NamePrefix = "cube-node-prod-a1"
	sets := client.AppsV1().StatefulSets(config.Namespace)
	desired := desiredSet(config, options, template, node.Name)
	key, _ := nodeIdentity(node.Name)
	existing := desired.DeepCopy()
	existing.Name = options.NamePrefix + "-" + key
	existing.UID = "existing"
	existing.Generation = 1
	existing.Status = apps.StatefulSetStatus{ObservedGeneration: 1, ReadyReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "rev", UpdateRevision: "rev"}
	if _, err := sets.Create(ctx, existing, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.reconcileNodes(ctx, config, options, template); err != nil {
		t.Fatal(err)
	}
	if _, err := sets.Get(ctx, existing.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("ready StatefulSet %s was removed: %v", existing.Name, err)
	}
	if _, err := sets.Get(ctx, desired.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("replacement StatefulSet %s was created next to a ready set: %v", desired.Name, err)
	}
}
