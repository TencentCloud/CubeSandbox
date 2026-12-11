// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

type redisDoer interface {
	Do(cmd string, args ...interface{}) (interface{}, error)
}

// Store persists authoritative idle policy metadata in the shared Redis hash.
type Store struct {
	doer redisDoer
}

func NewStore(doer redisDoer) *Store { return &Store{doer: doer} }

// deletePolicy is idempotent: HDEL of an already absent policy succeeds.
func (s *Store) deletePolicy(sandboxID string) error {
	if s == nil || s.doer == nil || sandboxID == "" {
		return errors.New("idle policy store unavailable")
	}
	_, err := s.doer.Do("HDEL", MetaKey, sandboxID)
	return err
}

// LoadMeta reads a single policy snapshot. A missing row returns nil.
func (s *Store) LoadMeta(ctx context.Context, sandboxID string) (*SandboxLifecycleMeta, error) {
	if s == nil || s.doer == nil || sandboxID == "" {
		return nil, nil
	}

	v, err := s.doer.Do("HGET", MetaKey, sandboxID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}

	meta, err := decodeLifecycleMeta(v)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		log.G(ctx).Warnf("lifecycle: HGET %s %s unexpected type %T", MetaKey, sandboxID, v)
	}
	return meta, nil
}

const loadMetasBatchSize = 512

// LoadMetas reads lifecycle snapshots in bounded Redis batches. Missing or
// malformed entries are omitted so one stale value does not hide valid rows.
func (s *Store) LoadMetas(ctx context.Context, sandboxIDs []string) (map[string]*SandboxLifecycleMeta, error) {
	if s == nil || s.doer == nil || len(sandboxIDs) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{}, len(sandboxIDs))
	ids := make([]string, 0, len(sandboxIDs))
	for _, sandboxID := range sandboxIDs {
		if sandboxID == "" {
			continue
		}
		if _, ok := seen[sandboxID]; ok {
			continue
		}
		seen[sandboxID] = struct{}{}
		ids = append(ids, sandboxID)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	metas := make(map[string]*SandboxLifecycleMeta, len(ids))
	args := make([]interface{}, 1, loadMetasBatchSize+1)
	args[0] = MetaKey
	for start := 0; start < len(ids); start += loadMetasBatchSize {
		end := min(start+loadMetasBatchSize, len(ids))
		args = args[:1]
		for _, sandboxID := range ids[start:end] {
			args = append(args, sandboxID)
		}

		v, err := s.doer.Do("HMGET", args...)
		if err != nil {
			return nil, err
		}
		values, ok := v.([]interface{})
		if !ok {
			return nil, fmt.Errorf("HMGET %s returned unexpected type %T", MetaKey, v)
		}
		if len(values) != end-start {
			return nil, fmt.Errorf("HMGET %s returned %d values for %d fields", MetaKey, len(values), end-start)
		}
		for i, value := range values {
			sandboxID := ids[start+i]
			if value == nil {
				continue
			}
			meta, err := decodeLifecycleMeta(value)
			if err != nil {
				log.G(ctx).Warnf("lifecycle: HMGET %s %s invalid value: %v", MetaKey, sandboxID, err)
				continue
			}
			if meta == nil {
				log.G(ctx).Warnf("lifecycle: HMGET %s %s unexpected type %T", MetaKey, sandboxID, value)
				continue
			}
			if meta.SandboxID != "" && meta.SandboxID != sandboxID {
				log.G(ctx).Warnf("lifecycle: HMGET %s %s contains sandbox %s", MetaKey, sandboxID, meta.SandboxID)
				continue
			}
			metas[sandboxID] = meta
		}
	}
	return metas, nil
}

func decodeLifecycleMeta(v interface{}) (*SandboxLifecycleMeta, error) {
	var raw []byte
	switch x := v.(type) {
	case []byte:
		raw = x
	case string:
		raw = []byte(x)
	default:
		return nil, nil
	}
	if len(raw) == 0 {
		return nil, nil
	}

	var meta *SandboxLifecycleMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errors.New("metadata is null")
	}
	return meta, nil
}

// writePolicy replaces the authoritative policy with a fresh policy_id and
// invalidates all older candidates. Callers serialize changes with the sandbox
// lifecycle lock.
func (s *Store) writePolicy(meta *SandboxLifecycleMeta) error {
	return s.writePolicyWithID(meta, "")
}

// writePolicyWithID writes the policy using presetPolicyID when non-empty
// (pre-generated for Create/Resume so Cubelet's timer matches Redis immediately),
// or generates a new UUID otherwise.
func (s *Store) writePolicyWithID(meta *SandboxLifecycleMeta, presetPolicyID string) error {
	if s == nil || s.doer == nil || meta == nil || meta.SandboxID == "" {
		return errors.New("idle policy store unavailable")
	}
	if presetPolicyID != "" {
		meta.PolicyID = presetPolicyID
	} else {
		meta.PolicyID = uuid.NewString()
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	_, err = s.doer.Do("HSET", MetaKey, meta.SandboxID, payload)
	return err
}

var defaultStore atomic.Pointer[Store]

func setDefaultStore(s *Store) { defaultStore.Store(s) }

func getDefaultStore() *Store { return defaultStore.Load() }
