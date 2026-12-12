// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ErrMetaMismatch reports that a meta image does not describe the composite
// layout of the manifest.
var ErrMetaMismatch = errors.New("rootfs manifest: meta does not match manifest")

// On-disk EROFS superblock and device slot layout (little endian).
const (
	superblockOffset  = 1024
	superblockSize    = 128
	erofsMagic        = 0xE0F5E1E2
	sbBlkszbitsOff    = 12
	sbBlocksOff       = 36
	sbExtraDevicesOff = 86
	sbDevtSlotoffOff  = 88

	deviceSlotSize   = 128
	slotBlocksLoOff  = 64
	slotUniaddrLoOff = 68
	slotHighBitsOff  = 72 // high bits of blocks/uniaddr; must be zero
	slotHighBitsEnd  = 80
	blockSizeBits    = 12
)

// VerifyMeta checks that r, an EROFS meta image produced by mkfs.erofs
// rebuild mode from the manifest's layers and inject layer (in that order),
// records the same layout as the manifest: one device per blob, each with
// the blob's block count at the blob's composite offset (uniaddr).
func (m *Manifest) VerifyMeta(r io.ReaderAt) error {
	sb := make([]byte, superblockSize)
	if _, err := r.ReadAt(sb, superblockOffset); err != nil {
		return fmt.Errorf("%w: read superblock: %v", ErrMetaMismatch, err)
	}
	le := binary.LittleEndian
	if le.Uint32(sb) != erofsMagic {
		return fmt.Errorf("%w: not an EROFS image", ErrMetaMismatch)
	}
	if bits := sb[sbBlkszbitsOff]; bits != blockSizeBits {
		return fmt.Errorf("%w: block size 2^%d, want %d", ErrMetaMismatch, bits, BlockSize)
	}
	if blocks := int64(le.Uint32(sb[sbBlocksOff:])); blocks*BlockSize != m.Meta.Size {
		return fmt.Errorf("%w: meta has %d blocks, manifest meta size is %d bytes",
			ErrMetaMismatch, blocks, m.Meta.Size)
	}
	extents := m.Extents()[1:] // devices: layers..., inject
	n := int(le.Uint16(sb[sbExtraDevicesOff:]))
	if n != len(extents) {
		return fmt.Errorf("%w: device table has %d devices, manifest has %d blobs after meta",
			ErrMetaMismatch, n, len(extents))
	}
	slotBase := int64(le.Uint16(sb[sbDevtSlotoffOff:])) * deviceSlotSize
	slot := make([]byte, deviceSlotSize)
	for i, e := range extents {
		if _, err := r.ReadAt(slot, slotBase+int64(i)*deviceSlotSize); err != nil {
			return fmt.Errorf("%w: read device slot %d: %v", ErrMetaMismatch, i, err)
		}
		for _, b := range slot[slotHighBitsOff:slotHighBitsEnd] {
			if b != 0 {
				return fmt.Errorf("%w: device %d uses addresses beyond 32 bits", ErrMetaMismatch, i)
			}
		}
		blocks := int64(le.Uint32(slot[slotBlocksLoOff:]))
		uniaddr := int64(le.Uint32(slot[slotUniaddrLoOff:]))
		if blocks*BlockSize != e.Blob.Size || uniaddr*BlockSize != e.Offset {
			return fmt.Errorf("%w: device %d is %d blocks at block %d, manifest %s[%d] is %d bytes at offset %d",
				ErrMetaMismatch, i, blocks, uniaddr, e.Role, e.Index, e.Blob.Size, e.Offset)
		}
	}
	return nil
}
