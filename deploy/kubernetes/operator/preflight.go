package main

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type preflightSelection struct {
	Compute map[string]string `json:"compute"`
	PVM     map[string]string `json:"pvm"`
	Rollout rolloutOptions    `json:"rollout"`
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
		if owner != nil && owner.Kind == "ConfigMap" && owner.Name == c.templateName && set.Labels[componentLabel] == cubeNodeComponent {
			existing[set.Annotations[targetNode]] = true
		}
	}
	targets, err := selectPVMTargets(nodes.Items, selection, existing)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(targets, "\n")), 0644)
}

func selectPVMTargets(nodes []core.Node, selection preflightSelection, existing map[string]bool) ([]string, error) {
	scope := evaluateRolloutScope(nodes, selection.Rollout)
	if err := scope.validate(nodes, selection.Rollout); err != nil {
		return nil, err
	}
	selector := labels.SelectorFromSet(selection.PVM)
	var targets []string
	for _, node := range nodes {
		if selector.Matches(labels.Set(node.Labels)) && (!existing[node.Name] || scope.TargetNodes[node.Name]) {
			targets = append(targets, "node/"+node.Name)
		}
	}
	sort.Strings(targets)
	return targets, nil
}
