// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package rootfsmanifest defines the rootfs manifest of a layered EROFS
// rootfs artifact and the rules every party (CubeTemplateCenter, CubeMaster,
// Cubelet) must agree on: canonical encoding and digest, where each blob
// lands in the composite image, the object keys blobs are stored under, and
// self-consistency against the meta device table written by mkfs.erofs
// rebuild mode.
//
// Composite image layout:
//
//	meta | layer[0] | layer[1] | ... | inject | zero padding to 2 MiB
//
// Every blob is a whole number of 4 KiB blocks and starts at the block right
// after the previous one, which is the unified address (uniaddr) recorded in
// the meta device table.
package rootfsmanifest

import "slices"

const (
	// BlockSize is the EROFS block size used for every blob.
	BlockSize = 4096
	// CompositeAlign is the size unit the composite image is padded to
	// (pmem devices are mapped in 2 MiB units).
	CompositeAlign = 2 << 20
)

// Format is the rootfs format of an artifact.
type Format string

// FormatEROFS is the only format described by a rootfs manifest.
const FormatEROFS Format = "erofs"

// Role is the part a blob plays in the composite image.
type Role string

const (
	RoleMeta   Role = "meta"
	RoleLayer  Role = "layer"
	RoleInject Role = "inject"
)

// Blob describes one stored object: an uncompressed EROFS image that is
// stored compressed under ObjectKey.
type Blob struct {
	// DiffID is the OCI layer diffID ("sha256:<hex>") the blob was converted
	// from. Required for layers, optional for meta and inject.
	DiffID string `json:"diff_id,omitempty"`
	// SHA256 is the digest ("sha256:<hex>") of the uncompressed blob.
	SHA256 string `json:"sha256"`
	// Size is the uncompressed size in bytes; a multiple of BlockSize.
	Size int64 `json:"size"`
	// CompressedSize is the size of the stored object in bytes.
	CompressedSize int64 `json:"compressed_size"`
	// ObjectKey locates the compressed object in the artifact store.
	ObjectKey string `json:"object_key"`
}

// Manifest is the complete definition of a layered EROFS rootfs artifact.
// Build one with New or Parse; both return only valid manifests.
type Manifest struct {
	Format      Format `json:"format"`
	ConverterID string `json:"converter_id"`
	Meta        Blob   `json:"meta"`
	Layers      []Blob `json:"layers"`
	Inject      Blob   `json:"inject"`
	// CompositeSize is the size of the composite image after padding.
	CompositeSize int64 `json:"composite_size"`
}

// Extent is one blob placed in the composite image.
type Extent struct {
	Role Role
	// Index is the position among blobs of the same role (layers only;
	// zero for meta and inject).
	Index int
	Blob  Blob
	// Offset is the byte offset of the blob in the composite image.
	Offset int64
}

// New builds a manifest from its blobs, computing the composite size, and
// validates it.
func New(converterID string, meta Blob, layers []Blob, inject Blob) (*Manifest, error) {
	m := &Manifest{
		Format:      FormatEROFS,
		ConverterID: converterID,
		Meta:        meta,
		Layers:      slices.Clone(layers),
		Inject:      inject,
	}
	var end int64
	for _, e := range m.Extents() {
		end += e.Blob.Size
	}
	m.CompositeSize = alignUp(end, CompositeAlign)
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// Extents returns every blob in composite order with its byte offset.
func (m *Manifest) Extents() []Extent {
	out := make([]Extent, 0, len(m.Layers)+2)
	var off int64
	add := func(role Role, index int, b Blob) {
		out = append(out, Extent{Role: role, Index: index, Blob: b, Offset: off})
		off += b.Size
	}
	add(RoleMeta, 0, m.Meta)
	for i, l := range m.Layers {
		add(RoleLayer, i, l)
	}
	add(RoleInject, 0, m.Inject)
	return out
}
