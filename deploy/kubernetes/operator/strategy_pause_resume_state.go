package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const pausedKey = "paused-sandboxes.txt.gz"

type pauseResumeState struct {
	IsolatedByUpgrade bool      `json:"isolatedByUpgrade"`
	IsolatedAt        time.Time `json:"isolatedAt"`
	DrainStartedAt    time.Time `json:"drainStartedAt"`
	UploadStartedAt   time.Time `json:"uploadStartedAt,omitempty"`
	UnisolatedAt      time.Time `json:"unisolatedAt"`
	paused            []string
	config            *core.ConfigMap
}

func upgradeStateName(set *apps.StatefulSet) string { return set.Name + "-upgrade-state" }

func (s *pauseResumeStrategy) loadState(ctx context.Context, set *apps.StatefulSet) (*pauseResumeState, error) {
	config, err := s.configs.Get(ctx, upgradeStateName(set), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(config, set) {
		return nil, fmt.Errorf("upgrade state %s is not owned by StatefulSet %s", config.Name, set.Name)
	}
	state := &pauseResumeState{config: config}
	if err := json.Unmarshal([]byte(config.Data["meta.json"]), state); err != nil {
		return nil, err
	}
	state.paused, err = decodeSandboxIDs(config.BinaryData[pausedKey])
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", pausedKey, err)
	}
	return state, nil
}

func (s *pauseResumeStrategy) saveState(ctx context.Context, state *pauseResumeState, create bool) error {
	config := state.config
	meta, err := json.Marshal(state)
	if err != nil {
		return err
	}
	config.Data = map[string]string{"meta.json": string(meta)}
	config.BinaryData = nil
	if len(state.paused) > 0 {
		encoded, err := encodeSandboxIDs(state.paused)
		if err != nil {
			return err
		}
		config.BinaryData = map[string][]byte{pausedKey: encoded}
	}
	if create {
		state.config, err = s.configs.Create(ctx, config, metav1.CreateOptions{})
	} else {
		state.config, err = s.configs.Update(ctx, config, metav1.UpdateOptions{})
	}
	return err
}

func (s *pauseResumeStrategy) deleteState(ctx context.Context, state *pauseResumeState) error {
	err := s.configs.Delete(ctx, state.config.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &state.config.UID}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func encodeSandboxIDs(ids []string) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := io.WriteString(writer, strings.Join(ids, "\n"))
	if err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeSandboxIDs(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	plain, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if len(plain) == 0 {
		return nil, nil
	}
	return strings.Split(string(plain), "\n"), nil
}

func (state *pauseResumeState) recordPaused(ids ...string) {
	state.paused = append(state.paused, ids...)
	slices.Sort(state.paused)
	state.paused = slices.Compact(state.paused)
}
