package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	restartOperationKey = "cube.tencent.com/restart-operation"
	pvmNotReadyTaintKey = "cube.tencent.com/pvm-not-ready"
)

func hasPVMGateTaint(node *core.Node) bool {
	if node == nil {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == pvmNotReadyTaintKey {
			return true
		}
	}
	return false
}

type nodeRestart struct {
	Target  string    `json:"target"`
	UID     types.UID `json:"originPodUID"`
	Started time.Time `json:"started"`
}

func replacementReady(pod *core.Pod, old types.UID) bool {
	return pod != nil && pod.UID != old && pod.DeletionTimestamp == nil && podReady(pod)
}

func (c *controller) beginRestart(ctx context.Context, anchor *apps.StatefulSet, pod *core.Pod) error {
	data, err := json.Marshal(nodeRestart{Target: pod.Name, UID: pod.UID, Started: time.Now()})
	if err != nil {
		return err
	}
	anchor.Annotations[restartOperationKey] = string(data)
	if anchor.Annotations[upgradePhaseKey] == "" {
		anchor.Annotations[upgradeStrategyKey] = pauseResume
		anchor.Annotations[upgradePhaseKey] = preparingPhase
	}
	_, err = c.client.AppsV1().StatefulSets(c.namespace).Update(ctx, anchor, metav1.UpdateOptions{})
	return err
}

func (c *controller) reconcileRestart(ctx context.Context, options settings, node *core.Node, anchor *apps.StatefulSet, live nodeSets, data string) error {
	pods := c.client.CoreV1().Pods(c.namespace)
	var operation nodeRestart
	if err := json.Unmarshal([]byte(data), &operation); err != nil {
		return err
	}
	target := anchor
	var stopping []string
	addStopping := func(backend string) {
		if backend != "" && !slices.Contains(stopping, backend) {
			stopping = append(stopping, backend)
		}
	}
	if operation.Target != anchor.Name+"-0" {
		target = nil
		for _, set := range live {
			if backend := storageBackend(set); backend != "" && operation.Target == set.Name+"-0" {
				target = set
				addStopping(backend)
				break
			}
		}
		if target == nil {
			return fmt.Errorf("restart target %s is not managed on node %s", operation.Target, node.Name)
		}
	}
	for _, set := range live {
		backend := storageBackend(set)
		if backend == "" || scaledDown(set) || set.Name == target.Name {
			continue
		}
		storagePod, err := pods.Get(ctx, set.Name+"-0", metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && storagePod.DeletionTimestamp != nil) {
			addStopping(backend)
			continue
		}
		if err != nil {
			return err
		}
	}
	if hasPVMGateTaint(node) {
		for _, set := range live {
			if backend := storageBackend(set); backend != "" && !scaledDown(set) {
				addStopping(backend)
			}
		}
	}
	slices.Sort(stopping)
	pod, err := pods.Get(ctx, operation.Target, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		pod = nil
	} else if err != nil {
		return err
	}
	if isPreparingPhase(anchor.Annotations[upgradePhaseKey]) {
		pause := options.UpgradeStrategy.PauseResume
		budget := pause.drainTimeout()
		if len(stopping) > 0 || pause.UploadPolicy == uploadPolicyUpload {
			uploadSeconds := pause.UploadTimeoutSeconds
			if uploadSeconds == 0 {
				uploadSeconds = 600
			}
			budget += time.Duration(uploadSeconds) * time.Second
		}
		deadline := operation.Started.Add(budget)
		if pod == nil || pod.UID != operation.UID || !time.Now().Before(deadline) {
			return c.updateUpgradePhase(ctx, anchor, finalizingPhase)
		}
		drainCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		ready, detail, err := options.strategy.Prepare(drainCtx, node, anchor, stopping)
		if err != nil || !ready {
			if detail != "" {
				return errors.Join(err, c.updateUpgradePhase(ctx, anchor, strategyPhase(preparingPhase, detail)))
			}
			return err
		}
		return c.updateUpgradePhase(ctx, anchor, finalizingPhase)
	}
	if !replacementReady(pod, operation.UID) || !metav1.IsControlledBy(pod, target) {
		return nil
	}
	for _, set := range live {
		backend := storageBackend(set)
		if backend == "" || scaledDown(set) || set.Name == target.Name {
			continue
		}
		if target != anchor && !slices.Contains(stopping, backend) {
			continue
		}
		storagePod, err := pods.Get(ctx, set.Name+"-0", metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err != nil || !replacementReady(storagePod, "") || !metav1.IsControlledBy(storagePod, set) {
			return nil
		}
	}
	done, _, err := options.strategy.Finalize(ctx, node, anchor)
	if err != nil || !done {
		return err
	}
	delete(anchor.Annotations, restartOperationKey)
	return c.updateUpgradePhase(ctx, anchor, "")
}
