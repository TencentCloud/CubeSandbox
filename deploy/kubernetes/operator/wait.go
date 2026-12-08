package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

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
			return fmt.Errorf("compute rollout or node health checks have not converged")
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
	allNodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	selector := labels.SelectorFromSet(options.NodeSelector)
	knownNodes := make(map[string]*core.Node, len(allNodes.Items))
	var nodes []core.Node
	for index := range allNodes.Items {
		node := &allNodes.Items[index]
		knownNodes[node.Name] = node
		if selector.Matches(labels.Set(node.Labels)) {
			nodes = append(nodes, *node)
		}
	}
	scope := evaluateRolloutScope(nodes, options.Rollout)
	if err := scope.validate(nodes, options.Rollout); err != nil {
		return false, err
	}
	if len(nodes) == 0 && (options.Rollout.enabled() || once) {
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
	summary := fmt.Sprintf("rollout scope: enabled=%t target=%d/%d skipped=%d", options.Rollout.enabled(), len(scope.TargetNodes), len(nodes), len(nodes)-len(scope.TargetNodes))
	if progress["/scope"] != summary {
		log.Print(summary)
		progress["/scope"] = summary
	}
	sets, err := c.client.AppsV1().StatefulSets(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: managedLabel + "=" + managedValue})
	if err != nil {
		return false, err
	}
	byNode := make(map[string]nodeSets)
	busy := make(map[string]bool)
	var unavailable []string
	allReady := true
	for index := range sets.Items {
		set := &sets.Items[index]
		if metav1.IsControlledBy(set, config) {
			name := set.Annotations[targetNode]
			component := set.Labels[componentLabel]
			if byNode[name] == nil {
				byNode[name] = make(nodeSets)
			}
			byNode[name][component] = set
			node := knownNodes[name]
			phase := set.Annotations[upgradePhaseKey]
			compute := node != nil && selector.Matches(labels.Set(node.Labels))
			if !compute && phase != "" {
				allReady = false
			}
			if !busy[name] && node != nil && (compute || (!options.DeleteOnUnlabel && node.Annotations[allowDelete] != "true")) && (!stable(set) || phase != "") {
				busy[name] = true
				unavailable = append(unavailable, name)
			}
		}
	}
	slices.Sort(unavailable)
	listed, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	pods := make(map[string]*core.Pod, len(listed.Items))
	for index := range listed.Items {
		pod := &listed.Items[index]
		pods[pod.Name] = pod
	}
	seenFailures := make(map[string]bool)
	checkImagePull := func(pod *core.Pod, node, stage string) error {
		for _, statuses := range [][]core.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
			for _, status := range statuses {
				waiting := status.State.Waiting
				if waiting == nil || (waiting.Reason != "InvalidImageName" && waiting.Reason != "ImagePullBackOff" && waiting.Reason != "ErrImagePull") {
					continue
				}
				key := string(pod.UID) + "/" + status.Name
				seenFailures[key] = true
				if _, seen := failingSince[key]; !seen {
					failingSince[key] = now
				}
				if once || now.Sub(failingSince[key]) >= pullFailureGrace {
					return fmt.Errorf("node=%s stage=%s container=%s image=%s: %s: %s", node, stage, status.Name, status.Image, waiting.Reason, waiting.Message)
				}
			}
		}
		return nil
	}
	for _, node := range nodes {
		desired := desiredSet(config, options, template, node.Name).Annotations[hashKey]
		stage, actual := "creating", "-"
		target := scope.TargetNodes[node.Name]
		mustWait := target || once
		scopeName, prefix := "skipped", ""
		if target {
			scopeName = "target"
		}
		var pod, pull *core.Pod
		live := byNode[node.Name]
		if set := live[cubeNodeComponent]; set != nil {
			pod = pods[set.Name+"-0"]
			actual, stage = set.Annotations[hashKey], "updating"
			healthy := stable(set) && pod != nil && metav1.IsControlledBy(pod, set) && pod.DeletionTimestamp == nil && pod.Labels[revisionLabel] == set.Status.UpdateRevision && podReady(pod)
			if !target {
				mustWait = mustWait || (actual == desired && set.Annotations[lastReadyKey] == "")
				stage = "skipped(unhealthy)"
				if healthy {
					stage = "skipped(ready)"
				}
			} else if actual == desired {
				stage = "waiting-ready"
				if healthy {
					stage = "ready"
				}
			} else if candidate := pendingPrepull(set, pods); candidate != nil && ownsPrepull(set, candidate) && candidate.DeletionTimestamp == nil && candidate.Annotations[hashKey] == desired && !prepullFailedBefore(candidate, options.ReleaseRevision) {
				pull, stage = candidate, "prepull"
			} else if stable(set) && len(unavailable) >= options.MaxUnavailable {
				stage = fmt.Sprintf("blocked(maxUnavailable=%d occupiedBy=%s)", options.MaxUnavailable, strings.Join(unavailable, ","))
			}
			if phase := set.Annotations[upgradePhaseKey]; phase != "" {
				stage = phase
				mustWait = true
			}
			if set.Annotations[provisioningKey] != "" {
				mustWait = true
				stage = "provisioning"
			}
		} else if !target {
			stage = "skipped(unhealthy)"
		}
		if stage == "skipped(unhealthy)" {
			prefix = "WARNING: "
		}
		line := fmt.Sprintf("%snode=%s ip=%s scope=%s stage=%s stsHash=%.8s/%.8s pod=%s prepull=%s", prefix, node.Name, strings.Join(nodeInternalIPs(node), ","), scopeName, stage, actual, desired, describePod(pod), describePod(pull))
		for _, workload := range options.Workloads {
			if workload.Name == cubeNodeComponent || !workload.matches(&node) {
				continue
			}
			set := live[workload.Name]
			state := "pending"
			if blocksInPlacePVM(workload.Name, live[cubeNodeComponent], &node, options.PVMKernelPattern) {
				if target {
					state = "blocked(in-place-pvm-unsupported)"
				} else {
					state = "skipped(in-place-pvm-unsupported)"
				}
			} else if set != nil {
				pod := pods[set.Name+"-0"]
				currentPod := pod != nil && metav1.IsControlledBy(pod, set) && pod.DeletionTimestamp == nil && set.Status.UpdateRevision != "" && pod.Labels[revisionLabel] == set.Status.UpdateRevision
				healthy := stable(set) && currentPod && podReady(pod)
				atDesired := mustWait && set.Annotations[hashKey] == workload.desired(config, options, node.Name).Annotations[hashKey]
				if healthy {
					if !target {
						state = "skipped(ready)"
					} else if atDesired {
						state = "ready"
					}
				} else {
					state = "updating:" + describePod(pod)
					if atDesired && currentPod && !podReady(pod) && set.Status.ObservedGeneration >= set.Generation {
						if err := checkImagePull(pod, node.Name, workload.Name); err != nil {
							return false, err
						}
					}
				}
			}
			if state != "ready" && !strings.HasPrefix(state, "skipped(") && mustWait {
				allReady = false
			}
			line += " " + workload.Name + "=" + state
		}
		for _, component := range retireableComponents(live) {
			if live[component] != nil && options.retireWorkload(component, &node, target) {
				allReady = false
				line += " " + component + "=retiring"
			}
		}
		if progress[node.Name] != line {
			log.Print(line)
			progress[node.Name] = line
		}
		if pull != nil && prepullFromRelease(pull, options.ReleaseRevision) {
			if err := checkImagePull(pull, node.Name, "prepull"); err != nil {
				return false, err
			}
			if pull.Status.Phase == core.PodFailed {
				return false, fmt.Errorf("node=%s stage=prepull images=%v: %s: %s", node.Name, podImages(pull), describePod(pull), pull.Status.Message)
			}
		}
		allReady = allReady && (!mustWait || stage == "ready" || stage == "skipped(ready)")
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
