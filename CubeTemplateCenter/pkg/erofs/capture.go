// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The inject layer is computed from what every image layer does to the
// inject paths. A build that reuses a stored layer blob does not read the
// layer tar, so each layer's capture is stored next to its blob and read
// back instead.

const (
	layerObjectKeySuffix   = ".erofs.zst"
	captureObjectKeySuffix = ".capture.json.zst"
)

// LayerCaptureObjectKey returns where the inject-path capture of the layer
// blob stored under layerObjectKey is kept, next to the blob. Whoever deletes
// the layer blob deletes it too. ok is false when layerObjectKey is not a
// layer blob object key.
func LayerCaptureObjectKey(layerObjectKey string) (key string, ok bool) {
	if !strings.HasPrefix(layerObjectKey, "erofs/layers/") || !strings.HasSuffix(layerObjectKey, layerObjectKeySuffix) {
		return "", false
	}
	return strings.TrimSuffix(layerObjectKey, layerObjectKeySuffix) + captureObjectKeySuffix, true
}

// captureVersion changes whenever the capture encoding does.
const captureVersion = 1

type captureFile struct {
	Version   int            `json:"version"`
	Paths     []string       `json:"paths"`
	Whiteouts []string       `json:"whiteouts,omitempty"`
	Opaques   []string       `json:"opaques,omitempty"`
	Entries   []captureEntry `json:"entries,omitempty"`
}

// captureEntry holds the tar header fields the inject layer uses.
type captureEntry struct {
	Name     string            `json:"name"`
	Type     byte              `json:"type"`
	Mode     int64             `json:"mode"`
	UID      int               `json:"uid"`
	GID      int               `json:"gid"`
	Uname    string            `json:"uname,omitempty"`
	Gname    string            `json:"gname,omitempty"`
	MTime    int64             `json:"mtime"`
	MTimeNs  int64             `json:"mtime_ns,omitempty"`
	Linkname string            `json:"linkname,omitempty"`
	Size     int64             `json:"size"`
	Xattrs   map[string]string `json:"xattrs,omitempty"`
	// Data is nil for entries whose content is not captured; a captured
	// empty file has empty, non-nil data.
	Data []byte `json:"data"`
}

// encodeCapture serializes the changes one layer makes to the paths of c.
func (c *injectCapture) encodeCapture(ch *layerChanges) ([]byte, error) {
	f := captureFile{Version: captureVersion, Paths: c.paths, Whiteouts: ch.whiteouts, Opaques: ch.opaques}
	f.Entries = make([]captureEntry, len(ch.entries))
	for i, e := range ch.entries {
		f.Entries[i] = captureEntry{
			Name: e.hdr.Name, Type: e.hdr.Typeflag, Mode: e.hdr.Mode,
			UID: e.hdr.Uid, GID: e.hdr.Gid, Uname: e.hdr.Uname, Gname: e.hdr.Gname,
			MTime: e.hdr.ModTime.Unix(), MTimeNs: int64(e.hdr.ModTime.Nanosecond()),
			Linkname: e.hdr.Linkname, Size: e.hdr.Size, Xattrs: xattrRecords(e.hdr.PAXRecords), Data: e.data,
		}
	}
	return json.Marshal(f)
}

// decodeCapture reads a capture back. It fails when the capture was taken
// for other inject paths, so a build never uses a capture that misses some.
func (c *injectCapture) decodeCapture(data []byte) (*layerChanges, error) {
	var f captureFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("decode layer capture: %w", err)
	}
	if f.Version != captureVersion {
		return nil, fmt.Errorf("layer capture version %d, want %d", f.Version, captureVersion)
	}
	if !slices.Equal(f.Paths, c.paths) {
		return nil, fmt.Errorf("layer capture is for inject paths %v, want %v", f.Paths, c.paths)
	}
	ch := &layerChanges{whiteouts: f.Whiteouts, opaques: f.Opaques, entries: make([]injectEntry, len(f.Entries))}
	for i, e := range f.Entries {
		ch.entries[i] = injectEntry{hdr: tar.Header{
			Name: e.Name, Typeflag: e.Type, Mode: e.Mode,
			Uid: e.UID, Gid: e.GID, Uname: e.Uname, Gname: e.Gname,
			ModTime: time.Unix(e.MTime, e.MTimeNs), Linkname: e.Linkname, Size: e.Size,
			PAXRecords: e.Xattrs,
		}, data: e.Data}
	}
	return ch, nil
}
