// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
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

// NewBoltStore returns the Store backed by db.
func NewBoltStore(db KVStore) Store {
	if db == nil {
		return nil
	}
	return &boltStore{db: db}
}

func validateRecord(key string, r Record) error {
	if r.Version != 1 || r.ID == "" || r.ID != key {
		return fmt.Errorf("version=%d id=%q key=%q", r.Version, r.ID, key)
	}
	if err := pathutil.ValidateSafeID(r.ID); err != nil {
		return err
	}
	for _, id := range r.Evidence.Identities {
		if id.PID <= 1 || id.StartTime == 0 {
			return fmt.Errorf("invalid runtime identity pid=%d start_time=%d", id.PID, id.StartTime)
		}
	}
	for _, c := range r.Evidence.Unresolved {
		if c.PID <= 1 || (c.Identity != nil && (c.Identity.PID != c.PID || c.Identity.StartTime == 0)) {
			return fmt.Errorf("invalid unresolved runtime pid=%d", c.PID)
		}
	}
	return nil
}

func (s *boltStore) LoadAll() ([]Record, map[string]struct{}, error) {
	all, err := s.db.ReadAll(IntentBucket)
	if err != nil {
		return nil, nil, err
	}
	var quarantined map[string]struct{}
	records := make([]Record, 0, len(all))
	for key, raw := range all {
		var r Record
		err := json.Unmarshal(raw, &r)
		if err == nil {
			err = validateRecord(key, r)
		}
		if err == nil {
			records = append(records, r)
			continue
		}
		// Only the bucket key identifies the owner of an invalid record.
		// Leave its bytes untouched for operator recovery.
		log := CubeLog.WithContext(context.Background())
		if pathutil.ValidateSafeID(key) != nil {
			log.Errorf("ignoring invalid resume intent key %q: %v", key, err)
			continue
		}
		if quarantined == nil {
			quarantined = make(map[string]struct{})
		}
		quarantined[key] = struct{}{}
		log.Errorf("quarantined resume intent %q; repair the record and restart Cubelet: %v", key, err)
	}
	return records, quarantined, nil
}

func (s *boltStore) Save(r Record) error {
	if err := validateRecord(r.ID, r); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.Set(IntentBucket, r.ID, data)
}

func (s *boltStore) Remove(id string) error {
	err := s.db.Delete(IntentBucket, id)
	if err == nil || errors.Is(err, utils.ErrorBucketNotFound) {
		return nil
	}
	return err
}
