// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
)

// On-disk EROFS layout used by SetRootMode (see erofs_fs.h).
const (
	erofsSuperOffset      = 1024
	erofsSuperMagic       = 0xE0F5E1E2
	erofsCompatSBChecksum = 0x1
	erofsIncompat48Bit    = 0x80
	erofsSIFMT            = 0o170000
	erofsSIFDIR           = 0o040000
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// SetRootMode sets the permission bits of the root directory of the EROFS
// image at path and refreshes the superblock checksum. mkfs.erofs rebuild
// mode always creates the root as 0777 and offers no option to change it.
// Only the root inode's i_mode and the checksum change, so the result stays
// a pure function of the input image.
func SetRootMode(path string, perm fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, erofsSuperOffset+128)
	if _, err := f.ReadAt(head, 0); err != nil {
		return fmt.Errorf("read erofs superblock of %s: %w", path, err)
	}
	sb := head[erofsSuperOffset:]
	if magic := binary.LittleEndian.Uint32(sb[0:]); magic != erofsSuperMagic {
		return fmt.Errorf("%s is not an erofs image (magic %#x)", path, magic)
	}
	compat := binary.LittleEndian.Uint32(sb[8:])
	blkszbits := uint(sb[12])
	if blkszbits < 12 || blkszbits > 16 {
		return fmt.Errorf("%s: unsupported erofs block size bits %d", path, blkszbits)
	}
	if incompat := binary.LittleEndian.Uint32(sb[80:]); incompat&erofsIncompat48Bit != 0 {
		return fmt.Errorf("%s: 48-bit erofs layout is not supported", path)
	}
	rootNID := int64(binary.LittleEndian.Uint16(sb[14:]))
	metaBlkAddr := int64(binary.LittleEndian.Uint32(sb[40:]))

	// i_mode sits at byte 4 of both the compact and the extended inode.
	modeOff := metaBlkAddr<<blkszbits + rootNID<<5 + 4
	var raw [2]byte
	if _, err := f.ReadAt(raw[:], modeOff); err != nil {
		return fmt.Errorf("read erofs root inode of %s: %w", path, err)
	}
	mode := binary.LittleEndian.Uint16(raw[:])
	if mode&erofsSIFMT != erofsSIFDIR {
		return fmt.Errorf("%s: erofs root inode is not a directory (mode %#o)", path, mode)
	}
	binary.LittleEndian.PutUint16(raw[:], mode&^0o7777|uint16(perm.Perm()))
	if _, err := f.WriteAt(raw[:], modeOff); err != nil {
		return fmt.Errorf("write erofs root inode of %s: %w", path, err)
	}
	if compat&erofsCompatSBChecksum == 0 {
		return f.Sync()
	}
	// The checksum covers the rest of block 0 after the superblock offset,
	// with the checksum field zeroed: crc32c seeded with ~0 and no final
	// inversion, as erofs-utils and the kernel compute it.
	block := make([]byte, (1<<blkszbits)-erofsSuperOffset)
	if _, err := f.ReadAt(block, erofsSuperOffset); err != nil {
		return fmt.Errorf("read erofs block 0 of %s: %w", path, err)
	}
	binary.LittleEndian.PutUint32(block[4:], 0)
	var sum [4]byte
	binary.LittleEndian.PutUint32(sum[:], SuperblockChecksum(block))
	if _, err := f.WriteAt(sum[:], erofsSuperOffset+4); err != nil {
		return fmt.Errorf("write erofs superblock checksum of %s: %w", path, err)
	}
	return f.Sync()
}

// SuperblockChecksum computes the EROFS superblock checksum of block, the
// rest of block 0 from the superblock offset on with the checksum field
// already zeroed.
func SuperblockChecksum(block []byte) uint32 {
	return ^crc32.Update(0, castagnoli, block)
}
