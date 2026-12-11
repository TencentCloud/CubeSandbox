package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type preflightSelection struct {
	Compute          map[string]string `json:"compute"`
	PVM              map[string]string `json:"pvm"`
	Rollout          rolloutOptions    `json:"rollout"`
	PVMKernelPattern string            `json:"pvmKernelPattern"`
}

func (c *controller) writePVMTargets(ctx context.Context, payload, path string) error {
	var selection preflightSelection
	if err := json.Unmarshal([]byte(payload), &selection); err != nil {
		return err
	}
	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selection.Compute).String()})
	if err != nil {
		return err
	}
	sets, err := c.client.AppsV1().StatefulSets(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: managedLabel + "=" + managedValue})
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for index := range sets.Items {
		set := &sets.Items[index]
		owner := metav1.GetControllerOf(set)
		if owner == nil || owner.Kind != "ConfigMap" || owner.Name != c.templateName {
			continue
		}
		if set.Labels[componentLabel] == cubeNodeComponent {
			existing[set.Annotations[targetNode]] = true
		}
	}
	targets, existingNonPVM, err := selectPVMTargets(nodes.Items, selection, existing)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(strings.Join(targets, "\n")), 0644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(filepath.Dir(path), "existing-non-pvm-nodes.txt"), []byte(strings.Join(existingNonPVM, "\n")), 0644)
}

func selectPVMTargets(nodes []core.Node, selection preflightSelection, existing map[string]bool) ([]string, []string, error) {
	scope := evaluateRolloutScope(nodes, selection.Rollout)
	if err := scope.validate(nodes, selection.Rollout); err != nil {
		return nil, nil, err
	}
	selector := labels.SelectorFromSet(selection.PVM)
	var targets, existingNonPVM []string
	for index := range nodes {
		node := &nodes[index]
		if !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		if !existing[node.Name] || scope.TargetNodes[node.Name] {
			targets = append(targets, "node/"+node.Name)
		}
		if existing[node.Name] && !nodeRunsPVMKernel(node, selection.PVMKernelPattern) && scope.TargetNodes[node.Name] {
			existingNonPVM = append(existingNonPVM, "node/"+node.Name)
		}
	}
	sort.Strings(targets)
	sort.Strings(existingNonPVM)
	return targets, existingNonPVM, nil
}
