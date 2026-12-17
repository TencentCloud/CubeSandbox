// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// IntentBucket lives in the same CubeStore shard layout as sandbox/v1.
const IntentBucket = "resume_intent/v1"

// KVStore is the minimal sharded key-value surface used by the bolt store.
type KVStore interface {
	ReadAll(bucket string) (map[string][]byte, error)
	Set(bucket, key string, value []byte) error
	Delete(bucket, key string) error
}

type boltStore struct {
	db KVStore
}

// NewBoltStore returns the CubeStore-backed intent store. The KVStore
// implementation resolves the live CubeStore under its own lock per call.
func NewBoltStore(db KVStore) Store {
	if db == nil {
		return nil
	}
	return &boltStore{db: db}
}

func (s *boltStore) LoadAll() ([]Record, error) {
	all, err := s.db.ReadAll(IntentBucket)
	if err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(all))
	for key, raw := range all {
		var r Record
		if err := json.Unmarshal(raw, &r); err != nil {
			logInvalidIntent(key, fmt.Errorf("decode: %w", err))
			continue
		}
		if r.Version != 1 || r.ID == "" || r.ID != key {
			logInvalidIntent(key, fmt.Errorf("version=%d id=%q", r.Version, r.ID))
			continue
		}
		records = append(records, r)
	}
	return records, nil
}

func logInvalidIntent(key string, err error) {
	CubeLog.WithContext(context.Background()).Errorf("skipping invalid resume intent %q: %v", key, err)
}

func (s *boltStore) Save(r Record) error {
	if r.ID == "" {
		return errors.New("resume intent requires an ID")
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.Set(IntentBucket, r.ID, data)
}

func (s *boltStore) Remove(id string) error {
	err := s.db.Delete(IntentBucket, id)
	if err == nil || errors.Is(err, utils.ErrorBucketNotFound) || errors.Is(err, utils.ErrorKeyNotFound) {
		return nil
	}
	return err
}
