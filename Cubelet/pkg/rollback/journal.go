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
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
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
		if entry.IsDir() || strings.HasPrefix(name, ".rollback-") {
			continue
		}
		hash, corrupt, ok := parseJournalFile(name)
		if !ok {
			if quarantine != nil {
				quarantine("", fmt.Errorf("ignoring unrecognized rollback journal file %s", name))
			}
			continue
		}
		path := filepath.Join(dir, name)
		canonical := hash + ".json"
		if corrupt {
			if quarantine == nil {
				return nil, nil, fmt.Errorf("quarantined rollback journal %s requires operator recovery", name)
			}
			quarantine(canonical, fmt.Errorf("quarantined journal %s requires operator recovery", name))
			continue
		}
		r, readErr := j.readRecord(path)
		if readErr != nil {
			if quarantine == nil {
				return nil, nil, readErr
			}
			if err := j.quarantineCorrupt(path); err != nil {
				return nil, nil, err
			}
			// Only the filename identifies an owner. Never manufacture a gate
			// from the embedded ID in a record that failed validation.
			quarantine(canonical, readErr)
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
	if r.Version != 1 || r.ID == "" || path != j.path(r.ID) || pathutil.ValidateSafeID(r.ID) != nil {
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

// journalFilenameHash accepts exactly the canonical name emitted by path.
func journalFilenameHash(name string) (string, bool) {
	if !strings.HasSuffix(name, ".json") {
		return "", false
	}
	hash := strings.TrimSuffix(name, ".json")
	decoded, err := hex.DecodeString(hash)
	return hash, err == nil && len(decoded) == sha256.Size && hash == strings.ToLower(hash)
}

// quarantineCorrupt renames a damaged record without replacing an older copy.
func (j *journal) quarantineCorrupt(path string) error {
	base := filepath.Base(path)
	for range 8 {
		dest := filepath.Join(j.dir, fmt.Sprintf("%s.corrupt.%d", base, time.Now().UnixNano()))
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		if err := os.Rename(path, dest); err != nil {
			return err
		}
		return j.syncDir()
	}
	return fmt.Errorf("quarantine rollback journal %s", path)
}

// parseJournalFile accepts <64-hex>.json, <64-hex>.json.corrupt, and
// <64-hex>.json.corrupt.<suffix>. Anything else is not a rollback record.
func parseJournalFile(name string) (hash string, corrupt, ok bool) {
	const marker = ".json.corrupt"
	if i := strings.Index(name, marker); i > 0 {
		hash = name[:i]
		tail := name[i+len(marker):]
		if tail != "" && (!strings.HasPrefix(tail, ".") || len(tail) < 2 || strings.ContainsAny(tail, `/\`)) {
			return "", false, false
		}
		if !validJournalHash(hash) {
			return "", false, false
		}
		return hash, true, true
	}
	if !strings.HasSuffix(name, ".json") {
		return "", false, false
	}
	hash = strings.TrimSuffix(name, ".json")
	if !validJournalHash(hash) {
		return "", false, false
	}
	return hash, false, true
}

func validJournalHash(hash string) bool {
	decoded, err := hex.DecodeString(hash)
	return err == nil && len(decoded) == sha256.Size && hash == strings.ToLower(hash)
}
