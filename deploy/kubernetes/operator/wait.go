package main

import (
	"context"
	"fmt"
	"log"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const pullFailureGrace = 30 * time.Second

func (c *controller) waitRollout(ctx context.Context, once bool) error {
	progress := make(map[string]string)
	failingSince := make(map[string]time.Time)
	for {
		ready, err := c.rolloutStatus(ctx, progress, failingSince, time.Now(), once)
		if err != nil || ready {
			return err
		}
		if once {
			return fmt.Errorf("not all compute nodes are Ready at the desired revision")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for compute rollout: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

func (c *controller) rolloutStatus(ctx context.Context, progress map[string]string, failingSince map[string]time.Time, now time.Time, once bool) (bool, error) {
	config, options, template, err := c.loadConfig(ctx)
	if err != nil {
		return false, err
	}
	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(options.NodeSelector).String()})
	if err != nil {
		return false, err
	}
	if len(nodes.Items) == 0 {
		if once {
			return false, fmt.Errorf("no compute nodes match placement.compute.nodeSelector")
		}
		if progress[""] == "" {
			log.Print("waiting for compute nodes to match placement.compute.nodeSelector")
			progress[""] = "waiting"
		}
		return false, nil
	}
	delete(progress, "")
	sets, err := c.client.AppsV1().StatefulSets(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: managedLabel + "=" + managedValue})
	if err != nil {
		return false, err
	}
	byNode := make(map[string]*apps.StatefulSet)
	for index := range sets.Items {
		set := &sets.Items[index]
		if metav1.IsControlledBy(set, config) {
			byNode[set.Annotations[targetNode]] = set
		}
	}
	listed, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	pods := make(map[string]*core.Pod, len(listed.Items))
	for index := range listed.Items {
		pod := &listed.Items[index]
		pods[pod.Name] = pod
	}
	allReady := true
	seenFailures := make(map[string]bool)
	for _, node := range nodes.Items {
		desired := desiredSet(config, options, template, node.Name).Annotations[hashKey]
		stage, actual := "creating", "-"
		var pod, pull *core.Pod
		if set := byNode[node.Name]; set != nil {
			pod = pods[set.Name+"-0"]
			actual, stage = set.Annotations[hashKey], "updating"
			if actual == desired {
				stage = "waiting-ready"
				if stable(set) && pod != nil && metav1.IsControlledBy(pod, set) && pod.DeletionTimestamp == nil && pod.Labels[revisionLabel] == set.Status.UpdateRevision && podReady(pod) {
					stage = "ready"
				}
			} else if candidate := pendingPrepull(set, pods); candidate != nil && ownsPrepull(set, candidate) && candidate.DeletionTimestamp == nil && candidate.Annotations[hashKey] == desired {
				pull, stage = candidate, "prepull"
			}
			if phase := set.Annotations[upgradePhaseKey]; phase != "" {
				stage = phase
			}
		}
		line := fmt.Sprintf("node=%s stage=%s stsHash=%.8s/%.8s pod=%s prepull=%s", node.Name, stage, actual, desired, describePod(pod), describePod(pull))
		if progress[node.Name] != line {
			log.Print(line)
			progress[node.Name] = line
		}
		if pull != nil {
			for _, status := range pull.Status.ContainerStatuses {
				waiting := status.State.Waiting
				if waiting == nil || (waiting.Reason != "InvalidImageName" && waiting.Reason != "ImagePullBackOff" && waiting.Reason != "ErrImagePull") {
					continue
				}
				key := string(pull.UID) + "/" + status.Name
				seenFailures[key] = true
				if _, seen := failingSince[key]; !seen {
					failingSince[key] = now
				}
				if once || now.Sub(failingSince[key]) >= pullFailureGrace {
					return false, fmt.Errorf("node=%s stage=prepull image=%s: %s: %s", node.Name, status.Image, waiting.Reason, waiting.Message)
				}
			}
			if pull.Status.Phase == core.PodFailed {
				return false, fmt.Errorf("node=%s stage=prepull images=%v: %s: %s", node.Name, podImages(pull), describePod(pull), pull.Status.Message)
			}
		}
		allReady = allReady && stage == "ready"
	}
	for key := range failingSince {
		if !seenFailures[key] {
			delete(failingSince, key)
		}
	}
	return allReady, nil
}

func podImages(pod *core.Pod) []string {
	images := make([]string, 0, len(pod.Spec.Containers))
	for _, container := range pod.Spec.Containers {
		images = append(images, container.Image)
	}
	return images
}

func describePod(pod *core.Pod) string {
	if pod == nil {
		return "-"
	}
	if pod.Status.Reason != "" {
		return string(pod.Status.Phase) + "/" + pod.Status.Reason
	}
	for _, statuses := range [][]core.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if waiting := status.State.Waiting; waiting != nil {
				return fmt.Sprintf("%s/%s:%s", pod.Status.Phase, status.Name, waiting.Reason)
			}
			if terminated := status.State.Terminated; terminated != nil && terminated.ExitCode != 0 {
				return fmt.Sprintf("%s/%s:%s(%d)", pod.Status.Phase, status.Name, terminated.Reason, terminated.ExitCode)
			}
		}
	}
	return string(pod.Status.Phase)
}
