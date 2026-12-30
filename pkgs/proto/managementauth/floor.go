// SPDX-License-Identifier: Apache-2.0

package managementauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
)

// The protected directory has a different lifetime from the projected bundle.
type floor struct {
	Revision      uint64
	Digest        [sha256.Size]byte
	Self, Master  string
	Named         bool
	Nodes, Owners map[string]string
	Revoked       []string
}
type checkpoint struct {
	Floor    floor
	Checksum [sha256.Size]byte
}

func makeFloor(s *Snapshot, digest [sha256.Size]byte, owners map[string]string) floor {
	f := floor{Revision: s.revision, Digest: digest, Self: s.selfURI, Master: s.masterURI, Named: s.named, Nodes: s.nodes, Owners: owners}
	if s.named {
		if f.Owners == nil {
			f.Owners = make(map[string]string)
		}
		maps.Copy(f.Owners, s.nodes)
	}
	for id := range s.revoked {
		f.Revoked = append(f.Revoked, hex.EncodeToString(id[:]))
	}
	slices.Sort(f.Revoked)
	return f
}

// Pin initializes a new dedicated directory from a trusted first bundle.
// It never repairs or overwrites an existing directory.
func Pin(dir string, role Role, dest string) error {
	s, err := Open(dir, role)
	if err != nil {
		return err
	}
	p := s.current.Load()
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	if err := persist(dest, makeFloor(p.snapshot, p.digest, nil)); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dest))
}

func privatePath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if directory != info.IsDir() || (!directory && !info.Mode().IsRegular()) ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("management state requires a private directory and regular file")
	}
	return nil
}

const maxFloorSize = 4 * maxBundleSize

func readFloor(dir string) (floor, error) {
	path := filepath.Join(dir, "floor.json")
	if err := privatePath(path, false); err != nil {
		return floor{}, err
	}
	fh, err := os.Open(path)
	if err != nil {
		return floor{}, err
	}
	defer fh.Close()
	data, err := io.ReadAll(io.LimitReader(fh, maxFloorSize+1))
	if err != nil {
		return floor{}, err
	}
	var c checkpoint
	if len(data) > maxFloorSize || json.Unmarshal(data, &c) != nil || c.Floor.Revision == 0 {
		return floor{}, errors.New("invalid management state")
	}
	// Detect accidental corruption. The administrator controls the directory.
	raw, err := json.Marshal(c.Floor)
	if err != nil || sha256.Sum256(raw) != c.Checksum {
		return floor{}, errors.New("damaged management state")
	}
	return c.Floor, nil
}

func (s *Store) acceptRevision(next *Snapshot, digest [sha256.Size]byte) error {
	if err := privatePath(s.stateDir, true); err != nil {
		return err
	}
	// Startup and changes serialize across processes. A crash leaves a
	// visible lock for the operator to inspect before restarting a writer.
	lock := filepath.Join(s.stateDir, "updating")
	if err := os.Mkdir(lock, 0700); err != nil {
		return err
	}
	defer os.Remove(lock)
	last, err := readFloor(s.stateDir)
	if err != nil {
		return err
	}
	if next.revision < last.Revision || (next.revision == last.Revision && digest != last.Digest) {
		return errors.New("management credentials conflict with the stored revision")
	}
	if last.Self != next.selfURI || last.Master != next.masterURI || last.Named != next.named ||
		(!maps.Equal(last.Nodes, next.nodes) && (!next.named || !sameNodes(last.Owners, last.Nodes, next.nodes))) {
		return errors.New("management credentials conflict with stored identities")
	}
	for _, id := range last.Revoked {
		b, err := hex.DecodeString(id)
		if err != nil || len(b) != sha256.Size {
			return errors.New("invalid stored revocation")
		}
		if _, ok := next.revoked[[sha256.Size]byte(b)]; !ok {
			return errors.New("management credentials omit a stored revocation")
		}
	}
	if next.revision > last.Revision {
		if err := persist(s.stateDir, makeFloor(next, digest, last.Owners)); err != nil {
			return err
		}
	} else if err := syncDirectory(s.stateDir); err != nil {
		// A prior rename could have succeeded just before its sync failed.
		return err
	}
	s.owners = last.Owners
	return nil
}

func persist(dir string, f floor) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	data, err := json.Marshal(checkpoint{f, sha256.Sum256(raw)})
	if err != nil {
		return err
	}
	if len(data) > maxFloorSize {
		return errors.New("management state exceeds size limit")
	}
	file, err := os.CreateTemp(dir, ".next-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(file.Name(), filepath.Join(dir, "floor.json")); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
