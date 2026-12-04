// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package rollback

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type journal struct{ dir string }

func (j *journal) path(id string) string {
	digest := sha256.Sum256([]byte(id))
	return filepath.Join(j.dir, hex.EncodeToString(digest[:])+".json")
}

func openJournal(dir string, quarantine func(string, error)) (*journal, []Record, error) {
	if dir == "" {
		return nil, nil, fmt.Errorf("rollback journal directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	j := &journal{dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var records []Record
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".json.corrupt") {
			if quarantine == nil {
				return nil, nil, fmt.Errorf("quarantined rollback journal %s requires operator recovery", name)
			}
			quarantine(strings.TrimSuffix(name, ".corrupt"), fmt.Errorf("quarantined journal %s requires operator recovery", name))
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		r, readErr := j.readRecord(path)
		if readErr != nil {
			if quarantine == nil {
				return nil, nil, readErr
			}
			if err := os.Rename(path, path+".corrupt"); err != nil {
				return nil, nil, err
			}
			if err := j.syncDir(); err != nil {
				return nil, nil, err
			}
			quarantine(name, readErr)
			// A mismatched embedded ID must also remain blocked. Retain an
			// additional quarantine marker so that gate survives another restart.
			if r.ID != "" && path != j.path(r.ID) {
				marker := j.path(r.ID) + ".corrupt"
				f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil && !os.IsExist(err) {
					return nil, nil, err
				}
				if err == nil {
					_, writeErr := f.WriteString("journal identity mismatch")
					syncErr := f.Sync()
					closeErr := f.Close()
					if writeErr != nil {
						return nil, nil, writeErr
					}
					if syncErr != nil {
						return nil, nil, syncErr
					}
					if closeErr != nil {
						return nil, nil, closeErr
					}
				}
				if err := j.syncDir(); err != nil {
					return nil, nil, err
				}
				quarantine(filepath.Base(j.path(r.ID)), readErr)
			}
			continue
		}
		records = append(records, r)
	}
	return j, records, nil
}

func (j *journal) readRecord(path string) (Record, error) {
	var r Record
	data, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("read rollback journal %s: %w", path, err)
	}
	if r.Version != 1 || r.ID == "" || path != j.path(r.ID) {
		return r, fmt.Errorf("invalid rollback journal %s", path)
	}
	for _, id := range r.Evidence.Identities {
		if id.PID <= 1 || id.StartTime == 0 {
			return r, fmt.Errorf("invalid runtime identity in %s", path)
		}
	}
	for _, c := range r.Evidence.Unresolved {
		if c.PID <= 1 || (c.Identity != nil && (c.Identity.PID != c.PID || c.Identity.StartTime == 0)) {
			return r, fmt.Errorf("invalid unresolved runtime in %s", path)
		}
	}
	return r, nil
}

func (j *journal) save(r Record) error {
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, ".rollback-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), j.path(r.ID)); err != nil {
		return err
	}
	return j.syncDir()
}

func (j *journal) remove(id string) error {
	if err := os.Remove(j.path(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return j.syncDir()
}

func (j *journal) syncDir() error {
	f, err := os.Open(j.dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
