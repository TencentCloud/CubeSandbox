package main

import (
	"context"
	"fmt"

	apps "k8s.io/api/apps/v1"
	policy "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func (c *controller) reconcilePDB(ctx context.Context, set *apps.StatefulSet) error {
	if set.DeletionTimestamp != nil {
		return nil
	}
	pdbs := c.client.PolicyV1().PodDisruptionBudgets(c.namespace)
	current, err := pdbs.Get(ctx, set.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if scaledDown(set) {
			return nil
		}
		minimum := intstr.FromInt32(1)
		_, err = pdbs.Create(ctx, &policy.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: set.Name, OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, apps.SchemeGroupVersion.WithKind("StatefulSet")),
			}},
			Spec: policy.PodDisruptionBudgetSpec{MinAvailable: &minimum, Selector: set.Spec.Selector.DeepCopy()},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(current, set) {
		return fmt.Errorf("disruption budget %s is not owned by this StatefulSet", set.Name)
	}
	if scaledDown(set) {
		return pdbs.Delete(ctx, current.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: ptr.To(current.UID)}})
	}
	return nil
}
