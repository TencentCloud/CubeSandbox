package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const preStopAudience = "cube-node-operator"

var errPreStopCaller = errors.New("token does not identify a pod on this node")

type preStopCaller struct {
	name, uid, node, username string
}

type restartRequest struct {
	ctx    context.Context
	caller preStopCaller
	result chan restartResponse
}

type restartResponse struct {
	set      *apps.StatefulSet
	deadline time.Time
	err      error
}

func (c *controller) authenticatePreStop(ctx context.Context, node, token string) (preStopCaller, error) {
	review, err := c.client.AuthenticationV1().TokenReviews().Create(ctx, &auth.TokenReview{
		Spec: auth.TokenReviewSpec{Token: token, Audiences: []string{preStopAudience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return preStopCaller{}, err
	}
	user := review.Status.User
	names := user.Extra["authentication.kubernetes.io/pod-name"]
	uids := user.Extra["authentication.kubernetes.io/pod-uid"]
	if !review.Status.Authenticated || len(names) != 1 || len(uids) != 1 ||
		!strings.HasPrefix(user.Username, "system:serviceaccount:"+c.namespace+":") {
		return preStopCaller{}, errPreStopCaller
	}
	return preStopCaller{name: names[0], uid: uids[0], node: node, username: user.Username}, nil
}

func (c *controller) registerPreStop(ctx context.Context, caller preStopCaller) (*apps.StatefulSet, time.Time, error) {
	pod, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, caller.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, time.Time{}, errPreStopCaller
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if string(pod.UID) != caller.uid || pod.Spec.NodeName != caller.node ||
		caller.username != "system:serviceaccount:"+c.namespace+":"+pod.Spec.ServiceAccountName {
		return nil, time.Time{}, errPreStopCaller
	}
	if pod.DeletionTimestamp == nil {
		return nil, time.Time{}, nil
	}
	deadline := pod.DeletionTimestamp.Time
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	set, err := c.startPreStop(ctx, pod)
	return set, deadline, err
}

func (c *controller) startPreStop(ctx context.Context, pod *core.Pod) (*apps.StatefulSet, error) {
	config, options, template, err := c.loadConfig(ctx)
	if err != nil {
		return nil, err
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "StatefulSet" || pod.Name != owner.Name+"-0" {
		return nil, fmt.Errorf("not an operator-managed pod")
	}
	sets := c.client.AppsV1().StatefulSets(c.namespace)
	target, err := sets.Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	component := target.Labels[componentLabel]
	if target.UID != owner.UID || !metav1.IsControlledBy(target, config) || target.Annotations[targetNode] != pod.Spec.NodeName ||
		(component != cubeNodeComponent && storageBackend(target) == "") {
		return nil, fmt.Errorf("not an operator-managed compute or storage pod")
	}
	if scaledDown(target) || target.DeletionTimestamp != nil {
		return nil, nil
	}
	node, err := c.client.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if !labels.SelectorFromSet(options.NodeSelector).Matches(labels.Set(node.Labels)) {
		return nil, nil
	}
	anchor := target
	if component != cubeNodeComponent {
		anchor, err = sets.Get(ctx, desiredSet(config, options, template, node.Name).Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !metav1.IsControlledBy(anchor, config) || scaledDown(anchor) || anchor.DeletionTimestamp != nil {
			return nil, nil
		}
	}
	phase := anchor.Annotations[upgradePhaseKey]
	if anchor.Annotations[restartOperationKey] != "" {
		if isPreparingPhase(phase) {
			return anchor, nil
		}
		return nil, nil
	}
	if phase == applyingPhase || phase == finalizingPhase || strings.HasPrefix(phase, finalizingPhase+":") {
		return nil, nil
	}
	return anchor, c.beginRestart(ctx, anchor, pod)
}

func (c *controller) preStop(w http.ResponseWriter, request *http.Request) {
	token, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "bound pod token required", http.StatusUnauthorized)
		return
	}
	authCtx, cancelAuth := context.WithTimeout(request.Context(), 5*time.Second)
	caller, err := c.authenticatePreStop(authCtx, request.PathValue("node"), token)
	cancelAuth()
	if errors.Is(err, errPreStopCaller) {
		http.Error(w, errPreStopCaller.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "token review unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := request.Context()
	result := make(chan restartResponse, 1)
	select {
	case c.restartRequests <- restartRequest{ctx: ctx, caller: caller, result: result}:
	case <-ctx.Done():
		http.Error(w, "pre-stop timed out", http.StatusGatewayTimeout)
		return
	}
	select {
	case response := <-result:
		if errors.Is(response.err, errPreStopCaller) {
			http.Error(w, errPreStopCaller.Error(), http.StatusForbidden)
			return
		}
		if response.err != nil {
			http.Error(w, "pre-stop registration failed", http.StatusServiceUnavailable)
			return
		}
		if response.set != nil {
			drainCtx, cancel := context.WithDeadline(ctx, response.deadline)
			defer cancel()
			if !c.awaitDrain(drainCtx, response.set) {
				http.Error(w, "pre-stop timed out", http.StatusGatewayTimeout)
				return
			}
		}
	case <-ctx.Done():
		http.Error(w, "pre-stop timed out", http.StatusGatewayTimeout)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *controller) awaitDrain(ctx context.Context, anchor *apps.StatefulSet) bool {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		set, err := c.client.AppsV1().StatefulSets(c.namespace).Get(ctx, anchor.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && (set.UID != anchor.UID || !isPreparingPhase(set.Annotations[upgradePhaseKey]))) {
			return true
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return false
		}
	}
}
