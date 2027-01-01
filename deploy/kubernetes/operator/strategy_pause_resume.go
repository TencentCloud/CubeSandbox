package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/utils/ptr"
)

const (
	upgradeBatchSize = 64
	schedulerSync    = 2 * time.Second
	updateTimeout    = 150 * time.Second
)

var upgradeHTTPClient = &http.Client{Timeout: updateTimeout}

type pauseResumeStrategy struct {
	api     upgradeAPI
	configs coreclient.ConfigMapInterface
	pods    coreclient.PodInterface
	config  pauseResumeConfig
	now     func() time.Time
}

func newPauseResumeStrategy(c *controller, options settings) (*pauseResumeStrategy, error) {
	for _, endpoint := range []string{options.OpsEndpoint, options.MasterEndpoint} {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, fmt.Errorf("pause-resume requires valid CubeOps and CubeMaster HTTP endpoints")
		}
	}
	config := options.UpgradeStrategy.PauseResume
	if config.DrainTimeoutSeconds < 1 || config.PauseConcurrency < 1 || config.ResumeConcurrency < 1 {
		return nil, fmt.Errorf("pause-resume requires a positive drain timeout and pause/resume concurrency")
	}
	if config.UploadPolicy == "" {
		config.UploadPolicy = uploadPolicyLocal
	}
	if config.UploadPolicy != uploadPolicyLocal && config.UploadPolicy != uploadPolicyUpload {
		return nil, fmt.Errorf("unsupported pause-resume uploadPolicy %q (supported: local, upload)", config.UploadPolicy)
	}
	if config.UploadTimeoutSeconds == 0 {
		config.UploadTimeoutSeconds = 600
	}
	if config.UploadTimeoutSeconds < 0 {
		return nil, fmt.Errorf("pause-resume requires a positive uploadTimeoutSeconds")
	}
	return &pauseResumeStrategy{
		api:     upgradeAPI{client: upgradeHTTPClient, ops: strings.TrimRight(options.OpsEndpoint, "/"), master: strings.TrimRight(options.MasterEndpoint, "/")},
		configs: c.client.CoreV1().ConfigMaps(c.namespace), pods: c.client.CoreV1().Pods(c.namespace),
		config: config, now: time.Now,
	}, nil
}

func (*pauseResumeStrategy) Name() string { return pauseResume }

func (s *pauseResumeStrategy) Prepare(ctx context.Context, node *core.Node, set *apps.StatefulSet, stoppingBackends []string) (bool, string, error) {
	if set.Annotations[upgradePhaseKey] == "" {
		if !stable(set) {
			return false, "", nil
		}
		return false, "isolating", nil
	}
	state, err := s.loadState(ctx, set)
	if apierrors.IsNotFound(err) {
		registered, err := s.api.node(ctx, node.Name)
		if err != nil {
			return false, "isolating", err
		}
		state = &pauseResumeState{IsolatedByUpgrade: !registered.SchedulingDisabled, DrainStartedAt: s.now(), config: &core.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: upgradeStateName(set), Namespace: set.Namespace, OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "apps/v1", Kind: "StatefulSet", Name: set.Name, UID: set.UID, Controller: ptr.To(true)},
			}},
		}}
		if err := s.saveState(ctx, state, true); err != nil {
			return false, "isolating", err
		}
	} else if err != nil {
		return false, "", err
	}
	gate := s.config.UploadPolicy == uploadPolicyUpload || len(stoppingBackends) != 0
	if !gate && !state.UploadStartedAt.IsZero() {
		state.UploadStartedAt = time.Time{}
		state.DrainStartedAt = s.now()
		if err := s.saveState(ctx, state, false); err != nil {
			return false, "pausing", err
		}
	}
	phase := "pausing"
	timeLeft := s.config.drainTimeout() - s.now().Sub(state.DrainStartedAt)
	if !state.UploadStartedAt.IsZero() {
		phase = "uploading"
		timeLeft = time.Duration(s.config.UploadTimeoutSeconds)*time.Second - s.now().Sub(state.UploadStartedAt)
	}
	timeoutError := func() error {
		if phase == "pausing" {
			return fmt.Errorf("node %s did not drain within %ds; Pod replacement is blocked", node.Name, s.config.DrainTimeoutSeconds)
		}
		diagnosticCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		inventory, err := s.api.inventory(diagnosticCtx, node.Name)
		if err != nil {
			return fmt.Errorf("node %s remote upload did not finish within %ds; Pod replacement is blocked (inventory: %w)", node.Name, s.config.UploadTimeoutSeconds, err)
		}
		pending, err := evaluateUploads(inventory, state.paused, s.config.UploadPolicy, stoppingBackends)
		if err != nil {
			return fmt.Errorf("node %s: %w; Pod replacement is blocked", node.Name, err)
		}
		if len(pending) == 0 {
			return fmt.Errorf("node %s exceeded the %ds remote upload budget; Pod replacement is blocked; increase uploadTimeoutSeconds or roll back", node.Name, s.config.UploadTimeoutSeconds)
		}
		return fmt.Errorf("node %s remote upload did not finish within %ds (uploading: %v); Pod replacement is blocked", node.Name, s.config.UploadTimeoutSeconds, pending)
	}
	if timeLeft <= 0 {
		return false, phase, timeoutError()
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeLeft)
	defer cancel()
	if state.IsolatedAt.IsZero() {
		if state.IsolatedByUpgrade {
			if err := s.api.isolate(drainCtx, node.Name, true, isolateDetailUpgrade); err != nil {
				return false, "isolating", err
			}
		}
		state.IsolatedAt = s.now()
		return false, "isolating", s.saveState(ctx, state, false)
	}
	if s.now().Sub(state.IsolatedAt) < schedulerSync {
		return false, "isolating", nil
	}
	for attempt := range 2 {
		inventory, err := s.api.inventory(drainCtx, node.Name)
		if err != nil {
			if ctx.Err() == nil && drainCtx.Err() != nil {
				return false, phase, timeoutError()
			}
			return false, phase, err
		}
		running, reconcile, inFlight, err := runningBatch(inventory, state.paused)
		if err != nil {
			return false, "pausing", err
		}
		if len(running) != 0 {
			return false, "pausing", s.pauseBatch(ctx, drainCtx, state, running)
		}
		if gate && len(reconcile) != 0 {
			s.reconcileBatch(drainCtx, reconcile)
			return false, "pausing", nil
		}
		if inFlight {
			return false, "pausing", nil
		}
		if gate {
			pending, err := evaluateUploads(inventory, state.paused, s.config.UploadPolicy, stoppingBackends)
			if err != nil {
				return false, "uploading", fmt.Errorf("node %s: %w; Pod replacement is blocked", node.Name, err)
			}
			if len(pending) != 0 {
				if state.UploadStartedAt.IsZero() {
					state.UploadStartedAt = s.now()
					return false, "uploading", s.saveState(ctx, state, false)
				}
				return false, "uploading", nil
			}
		}
		if attempt == 0 {
			timer := time.NewTimer(schedulerSync)
			select {
			case <-timer.C:
			case <-drainCtx.Done():
				timer.Stop()
				if ctx.Err() == nil {
					return false, phase, timeoutError()
				}
				return false, phase, drainCtx.Err()
			}
		}
	}
	return true, "resuming", drainCtx.Err()
}

func runningBatch(inventory []upgradeSandbox, paused []string) ([]string, []upgradeSandbox, bool, error) {
	tracked := make(map[string]bool, len(paused))
	for _, id := range paused {
		tracked[id] = true
	}
	var running, retry []string
	var reconcile []upgradeSandbox
	var inFlight bool
	for _, sandbox := range inventory {
		switch sandbox.Status {
		case sandboxCreated, sandboxPausing:
			inFlight = true
		case sandboxUnknown:
			inFlight = inFlight || tracked[sandbox.ID]
		case sandboxPaused:
			if sandbox.PauseStatus == "CREATING" && sandbox.ID != "" {
				if tracked[sandbox.ID] {
					if len(retry) < upgradeBatchSize {
						retry = append(retry, sandbox.ID)
					}
				} else if sandbox.PauseSnapshotID != "" && len(reconcile) < upgradeBatchSize {
					reconcile = append(reconcile, sandbox)
				}
			}
		case sandboxRunning:
			if sandbox.ID == "" {
				return nil, nil, false, fmt.Errorf("inventory returned a running sandbox without an ID")
			}
			if tracked[sandbox.ID] {
				if len(retry) < upgradeBatchSize {
					retry = append(retry, sandbox.ID)
				}
			} else if len(running) < upgradeBatchSize {
				running = append(running, sandbox.ID)
			}
		}
	}
	return append(running, retry[:min(len(retry), upgradeBatchSize-len(running))]...), reconcile, inFlight, nil
}

func (s *pauseResumeStrategy) pauseBatch(ctx, drainCtx context.Context, state *pauseResumeState, ids []string) error {
	added := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !slices.Contains(state.paused, id) {
			added[id] = true
		}
	}
	if len(added) != 0 {
		state.recordPaused(ids...)
		if err := s.saveState(ctx, state, false); err != nil {
			return err
		}
	}
	batchCtx, cancel := context.WithTimeout(drainCtx, updateTimeout)
	defer cancel()
	results := runUpgradeBatch(ids, s.config.PauseConcurrency, func(id string) error {
		return s.api.updateSandbox(batchCtx, "pause", id)
	})
	rejected := make(map[string]bool)
	for index, err := range results {
		if err == nil {
			continue
		}
		var status *masterStatus
		if errors.As(err, &status) && status.Code == masterConflict {
			if id := ids[index]; added[id] {
				rejected[id] = true
			}
			continue
		}
		log.Printf("pause sandbox %s: %v", ids[index], err)
	}
	if len(rejected) != 0 {
		state.paused = slices.DeleteFunc(state.paused, func(id string) bool { return rejected[id] })
		return s.saveState(ctx, state, false)
	}
	return nil
}

func (s *pauseResumeStrategy) reconcileBatch(drainCtx context.Context, targets []upgradeSandbox) {
	ids := make([]string, len(targets))
	snaps := make(map[string]string, len(targets))
	for i, target := range targets {
		ids[i] = target.ID
		snaps[target.ID] = target.PauseSnapshotID
	}
	batchCtx, cancel := context.WithTimeout(drainCtx, updateTimeout)
	defer cancel()
	results := runUpgradeBatch(ids, s.config.PauseConcurrency, func(id string) error {
		return s.api.reconcilePause(batchCtx, id, snaps[id])
	})
	for index, err := range results {
		if err == nil {
			continue
		}
		var status *masterStatus
		if errors.As(err, &status) && status.Code == masterConflict {
			continue
		}
		log.Printf("reconcile pause sandbox %s: %v", ids[index], err)
	}
}

func (s *pauseResumeStrategy) Finalize(ctx context.Context, _ *core.Node, set *apps.StatefulSet) (bool, string, error) {
	return s.finish(ctx, set, false, false)
}

func (s *pauseResumeStrategy) Abort(ctx context.Context, set *apps.StatefulSet, retiring bool) (bool, error) {
	done, _, err := s.finish(ctx, set, true, retiring)
	return done, err
}

func (s *pauseResumeStrategy) finish(ctx context.Context, set *apps.StatefulSet, abort, retiring bool) (bool, string, error) {
	state, err := s.loadState(ctx, set)
	if apierrors.IsNotFound(err) {
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	name := set.Annotations[targetNode]
	if !retiring && (!abort || len(state.paused) != 0) {
		ready, err := s.nodeOnline(ctx, name, set)
		if err != nil || !ready {
			return false, "waiting-node-ready", err
		}
	}
	if state.IsolatedByUpgrade && state.UnisolatedAt.IsZero() {
		if err := s.api.isolate(ctx, name, false, isolateDetailUpgrade); err != nil && !(retiring && isAPIStatus(err, http.StatusNotFound)) {
			return false, "unisolating", err
		}
		if retiring || len(state.paused) == 0 {
			return true, "", s.deleteState(ctx, state)
		}
		state.UnisolatedAt = s.now()
		return false, "unisolating", s.saveState(ctx, state, false)
	}
	if retiring || len(state.paused) == 0 {
		return true, "", s.deleteState(ctx, state)
	}
	if !state.UnisolatedAt.IsZero() && s.now().Sub(state.UnisolatedAt) < schedulerSync {
		return false, "unisolating", nil
	}
	s.resumeBatch(ctx, state)
	if len(state.paused) == 0 {
		return true, "", s.deleteState(ctx, state)
	}
	return false, "resuming", s.saveState(ctx, state, false)
}

func (s *pauseResumeStrategy) nodeOnline(ctx context.Context, name string, set *apps.StatefulSet) (bool, error) {
	pod, err := s.pods.Get(ctx, set.Name+"-0", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil || !podReady(pod) || pod.DeletionTimestamp != nil || !metav1.IsControlledBy(pod, set) {
		return false, err
	}
	registered, err := s.api.node(ctx, name)
	if err != nil {
		return false, err
	}
	return registered.Healthy && pod.Status.PodIP != "" && pod.Status.PodIP == registered.IP, nil
}

func (s *pauseResumeStrategy) resumeBatch(ctx context.Context, state *pauseResumeState) {
	count := min(len(state.paused), upgradeBatchSize)
	batchCtx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	results := runUpgradeBatch(state.paused[:count], s.config.ResumeConcurrency, func(id string) error {
		return s.api.updateSandbox(batchCtx, "resume", id)
	})
	var retry []string
	for index, err := range results {
		id := state.paused[index]
		if resumeConverged(err) {
			continue
		}
		if resumeSnapshotUnavailable(err) {
			log.Printf("skip upgrade resume for sandbox %s: %v", id, err)
			continue
		}
		log.Printf("resume sandbox %s: %v", id, err)
		retry = append(retry, id)
	}
	state.paused = append(state.paused[count:], retry...)
}

func runUpgradeBatch(ids []string, concurrency int, update func(string) error) []error {
	results := make([]error, len(ids))
	workers := min(concurrency, len(ids))
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for index := worker; index < len(ids); index += workers {
				results[index] = update(ids[index])
			}
		})
	}
	group.Wait()
	return results
}
