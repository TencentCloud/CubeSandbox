package main

import (
	"context"
	"fmt"
	"log"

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
)

func startupGate(spec *core.PodSpec) *core.Container {
	for index := range spec.InitContainers {
		if spec.InitContainers[index].Name == "cube-netns-gate" {
			return &spec.InitContainers[index]
		}
	}
	return nil
}

func ownsPrepull(set *apps.StatefulSet, pod *core.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "StatefulSet" && owner.Name == set.Name && owner.UID == set.UID {
			return true
		}
	}
	return false
}

func (c *controller) prepull(ctx context.Context, current, desired *apps.StatefulSet, pod *core.Pod) (bool, error) {
	spec := &desired.Spec.Template.Spec
	gate := startupGate(spec)
	old := startupGate(&current.Spec.Template.Spec)
	if gate == nil || gate.ImagePullPolicy == core.PullNever || (old != nil && old.Image == gate.Image) {
		return true, nil
	}
	if pod != nil {
		if !ownsPrepull(current, pod) {
			return false, fmt.Errorf("Pod %s is not owned by StatefulSet %s", pod.Name, current.Name)
		}
		if pod.DeletionTimestamp != nil {
			return false, nil
		}
		if pod.Annotations[hashKey] != desired.Annotations[hashKey] || pod.Status.Phase == core.PodFailed {
			return false, c.deletePrepull(ctx, pod)
		}
		return pod.Status.Phase == core.PodSucceeded, nil
	}
	policy := gate.ImagePullPolicy
	if policy == "" {
		policy = core.PullIfNotPresent
	}
	_, err := c.client.CoreV1().Pods(c.namespace).Create(ctx, &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            current.Name + prepullSuffix,
			Labels:          map[string]string{managedLabel: managedValue, "app.kubernetes.io/component": prepullComponent},
			Annotations:     map[string]string{hashKey: desired.Annotations[hashKey]},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: current.Name, UID: current.UID}},
		},
		Spec: core.PodSpec{
			NodeName:                     desired.Annotations[targetNode],
			Tolerations:                  spec.Tolerations,
			ServiceAccountName:           spec.ServiceAccountName,
			AutomountServiceAccountToken: ptr.To(false),
			ImagePullSecrets:             spec.ImagePullSecrets,
			RestartPolicy:                core.RestartPolicyNever,
			Containers: []core.Container{{
				Name: "prepull", Image: gate.Image, ImagePullPolicy: policy,
				Command: []string{"/usr/local/bin/cube-netns-init"}, Args: []string{"--help"},
			}},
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
