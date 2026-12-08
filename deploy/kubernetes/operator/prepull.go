package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"strconv"
	"strings"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	prepullSuffix    = "-prepull"
	prepullComponent = "cube-node-prepull"
	prepullSelector  = managedLabel + "=" + managedValue + ",app.kubernetes.io/component=" + prepullComponent
	prepullRevision  = "cube.tencent.com/prepull-release-revision"
)

type pullTarget struct {
	image  string
	policy core.PullPolicy
}

func changedImages(current, desired *core.PodSpec) []pullTarget {
	existing := make(map[string]bool)
	for _, containers := range [][]core.Container{current.InitContainers, current.Containers} {
		for _, container := range containers {
			existing[container.Image] = true
		}
	}
	positions := make(map[string]int)
	var targets []pullTarget
	for _, containers := range [][]core.Container{desired.InitContainers, desired.Containers} {
		for _, container := range containers {
			if container.ImagePullPolicy == core.PullNever || (existing[container.Image] && container.ImagePullPolicy != core.PullAlways) {
				continue
			}
			if index, ok := positions[container.Image]; ok {
				if container.ImagePullPolicy == core.PullAlways {
					targets[index].policy = core.PullAlways
				}
				continue
			}
			policy := container.ImagePullPolicy
			if policy == "" {
				policy = core.PullIfNotPresent
			}
			positions[container.Image] = len(targets)
			targets = append(targets, pullTarget{container.Image, policy})
		}
	}
	return targets
}

func prepullName(setName string) string {
	const limit = 63 - len(prepullSuffix)
	if len(setName) <= limit {
		return setName + prepullSuffix
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(setName)))
	return strings.TrimRight(setName[:limit-9], "-.") + "-" + digest[:8] + prepullSuffix
}

func pendingPrepull(set *apps.StatefulSet, pods map[string]*core.Pod) *core.Pod {
	if legacy := pods[set.Name+prepullSuffix]; legacy != nil {
		return legacy
	}
	return pods[prepullName(set.Name)]
}

func ownsPrepull(set *apps.StatefulSet, pod *core.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "StatefulSet" && owner.Name == set.Name && owner.UID == set.UID {
			return true
		}
	}
	return false
}

func prepullFailedBefore(pod *core.Pod, revision int) bool {
	return pod.Status.Phase == core.PodFailed && !prepullFromRelease(pod, revision)
}

func prepullFromRelease(pod *core.Pod, revision int) bool {
	return pod.Annotations[prepullRevision] == strconv.Itoa(revision)
}

func storagePullTargets(live nodeSets, desired []*apps.StatefulSet) []pullTarget {
	var targets []pullTarget
	for _, target := range desired {
		current := &core.PodSpec{}
		if set := live[target.Labels[componentLabel]]; set != nil && !scaledDown(set) {
			current = &set.Spec.Template.Spec
		}
		targets = append(targets, changedImages(current, &target.Spec.Template.Spec)...)
	}
	return targets
}

func mergePullTargets(groups ...[]pullTarget) []pullTarget {
	positions := make(map[string]int)
	var targets []pullTarget
	for _, group := range groups {
		for _, target := range group {
			if index, ok := positions[target.image]; ok {
				if target.policy == core.PullAlways {
					targets[index].policy = core.PullAlways
				}
				continue
			}
			positions[target.image] = len(targets)
			targets = append(targets, target)
		}
	}
	return targets
}

func (c *controller) prepull(ctx context.Context, current, desired *apps.StatefulSet, pod *core.Pod, timeout int64, revision int, extra []pullTarget) (bool, error) {
	spec := &desired.Spec.Template.Spec
	targets := mergePullTargets(changedImages(&current.Spec.Template.Spec, spec), extra)
	if pod != nil {
		if !ownsPrepull(current, pod) {
			return false, fmt.Errorf("Pod %s is not owned by StatefulSet %s", pod.Name, current.Name)
		}
		if pod.DeletionTimestamp != nil {
			return false, nil
		}
		if pod.Annotations[hashKey] != desired.Annotations[hashKey] || pod.Spec.ActiveDeadlineSeconds == nil || prepullFailedBefore(pod, revision) {
			return false, c.deletePrepull(ctx, pod)
		}
		return pod.Status.Phase == core.PodSucceeded, nil
	}
	if len(targets) == 0 {
		return true, nil
	}
	containers := make([]core.Container, 0, len(targets))
	for index, target := range targets {
		containers = append(containers, core.Container{
			Name: fmt.Sprintf("pull-%d", index), Image: target.image, ImagePullPolicy: target.policy,
			Command: []string{"/bin/true"},
		})
	}
	_, err := c.client.CoreV1().Pods(c.namespace).Create(ctx, &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            prepullName(current.Name),
			Labels:          map[string]string{managedLabel: managedValue, "app.kubernetes.io/component": prepullComponent},
			Annotations:     map[string]string{hashKey: desired.Annotations[hashKey], prepullRevision: strconv.Itoa(revision)},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: current.Name, UID: current.UID}},
		},
		Spec: core.PodSpec{
			NodeName:                     desired.Annotations[targetNode],
			Tolerations:                  spec.Tolerations,
			ServiceAccountName:           spec.ServiceAccountName,
			AutomountServiceAccountToken: ptr.To(false),
			ImagePullSecrets:             spec.ImagePullSecrets,
			RestartPolicy:                core.RestartPolicyNever,
			HostNetwork:                  true,
			ActiveDeadlineSeconds:        ptr.To(timeout),
			Containers:                   containers,
		},
	}, metav1.CreateOptions{})
	return false, err
}

func (c *controller) cleanupPrepull(ctx context.Context, set *apps.StatefulSet, pod *core.Pod) {
	if pod != nil && pod.DeletionTimestamp == nil && ownsPrepull(set, pod) {
		if err := c.deletePrepull(ctx, pod); err != nil {
			log.Printf("cleanup pre-pull Pod %s: %v", pod.Name, err)
		}
	}
}

func (c *controller) deletePrepull(ctx context.Context, pod *core.Pod) error {
	err := c.client.CoreV1().Pods(c.namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
