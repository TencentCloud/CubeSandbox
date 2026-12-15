// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand"
	"os"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func TestIsLayoutDigest(t *testing.T) {
	m := sampleManifest(t)
	digest, err := m.CompositeDigest()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		digest: true,
		"sha256:" + digest[len("erofs-layout-sha256:"):]:    false, // sha256: prefix, not the layout prefix
		digest[len("erofs-layout-sha256:"):]:                false, // bare hex, no prefix
		"erofs-layout-sha256:" + stringsRepeatByte('A', 64): false, // uppercase hex
		"erofs-layout-sha256:" + stringsRepeatByte('a', 63): false, // too short
		"erofs-layout-sha256:" + stringsRepeatByte('a', 65): false, // too long
		"": false,
	}
	for s, want := range cases {
		if got := rootfsmanifest.IsLayoutDigest(s); got != want {
			t.Errorf("IsLayoutDigest(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestCompositeDigestSensitivity(t *testing.T) {
	base := sampleManifest(t)
	baseDigest, err := base.CompositeDigest()
	if err != nil {
		t.Fatal(err)
	}

	// Every mutation keeps the manifest valid, so the digest is always
	// computed and compared.
	changesDigest := map[string]func(m *rootfsmanifest.Manifest){
		"meta sha changes":   func(m *rootfsmanifest.Manifest) { m.Meta.SHA256 = sha('9') },
		"layer sha changes":  func(m *rootfsmanifest.Manifest) { m.Layers[1].SHA256 = sha('9') },
		"inject sha changes": func(m *rootfsmanifest.Manifest) { m.Inject.SHA256 = sha('9') },
		"size changes":       func(m *rootfsmanifest.Manifest) { m.Layers[0].Size += rootfsmanifest.BlockSize },
		"order changes":      func(m *rootfsmanifest.Manifest) { m.Layers[0], m.Layers[1] = m.Layers[1], m.Layers[0] },
	}
	for name, mutate := range changesDigest {
		t.Run(name, func(t *testing.T) {
			m := sampleManifest(t)
			mutate(m)
			got, err := m.CompositeDigest()
			if err != nil {
				t.Fatalf("CompositeDigest: %v", err)
			}
			if got == baseDigest {
				t.Fatalf("CompositeDigest unchanged after %s", name)
			}
		})
	}

	unchangedDigest := map[string]func(m *rootfsmanifest.Manifest){
		"object key changes":      func(m *rootfsmanifest.Manifest) { m.Meta.ObjectKey = "rootfs/blobs/different" },
		"compressed size changes": func(m *rootfsmanifest.Manifest) { m.Meta.CompressedSize = 999999 },
		"converter id changes":    func(m *rootfsmanifest.Manifest) { m.ConverterID = "some-other-converter" },
	}
	for name, mutate := range unchangedDigest {
		t.Run(name, func(t *testing.T) {
			m := sampleManifest(t)
			mutate(m)
			got, err := m.CompositeDigest()
			if err != nil {
				t.Fatalf("CompositeDigest: %v", err)
			}
			if got != baseDigest {
				t.Fatalf("CompositeDigest changed after %s: got %s, want %s", name, got, baseDigest)
			}
		})
	}
}

// buildRealComposite assembles a real 2 MiB composite image out of the real
// testdata meta device table plus deterministic pseudo-random layer/inject
// bytes, returning the bytes and a manifest whose blob shas/sizes were
// computed directly from those bytes (never copied from sampleManifest).
func buildRealComposite(t *testing.T) ([]byte, *rootfsmanifest.Manifest) {
	t.Helper()
	meta, err := os.ReadFile("testdata/meta-3dev.erofs")
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != 4096 {
		t.Fatalf("testdata meta size = %d, want 4096", len(meta))
	}
	rng := rand.New(rand.NewSource(42))
	layer0 := randomBytes(rng, 20480)
	layer1 := randomBytes(rng, 16384)
	inject := randomBytes(rng, 8192)

	composite := make([]byte, 0, 2<<20)
	composite = append(composite, meta...)
	composite = append(composite, layer0...)
	composite = append(composite, layer1...)
	composite = append(composite, inject...)
	composite = append(composite, make([]byte, (2<<20)-len(composite))...)

	m, err := rootfsmanifest.New(rootfsmanifest.ConverterID(),
		digestBlob(meta, "m"),
		[]rootfsmanifest.Blob{digestLayerBlob(layer0, "l0", sha('c')), digestLayerBlob(layer1, "l1", sha('e'))},
		digestBlob(inject, "inj"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return composite, m
}

func randomBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	if _, err := rng.Read(b); err != nil {
		panic(err)
	}
	return b
}

func digestBlob(data []byte, key string) rootfsmanifest.Blob {
	sum := sha256.Sum256(data)
	return rootfsmanifest.Blob{
		SHA256:         "sha256:" + hex.EncodeToString(sum[:]),
		Size:           int64(len(data)),
		CompressedSize: int64(len(data))/2 + 1,
		ObjectKey:      "rootfs/blobs/" + key,
	}
}

func digestLayerBlob(data []byte, key, diffID string) rootfsmanifest.Blob {
	b := digestBlob(data, key)
	b.DiffID = diffID
	return b
}

// TestCompositeDigestMatchesRealFile is the fixture-vs-formula cross-check:
// a real composite image (real mkfs.erofs meta plus
// deterministic layer/inject bytes of matching sizes) must pass both
// VerifyMeta and VerifyComposite, and CompositeDigest, computed purely from
// the manifest, must be reproducible by independently re-hashing the file's
// own segments.
func TestCompositeDigestMatchesRealFile(t *testing.T) {
	composite, m := buildRealComposite(t)
	if len(composite) != 2<<20 {
		t.Fatalf("composite size = %d, want %d", len(composite), 2<<20)
	}

	metaReader := bytes.NewReader(composite[:4096])
	if err := m.VerifyMeta(metaReader); err != nil {
		t.Fatalf("VerifyMeta: %v", err)
	}

	r := bytes.NewReader(composite)
	if err := m.VerifyComposite(r, int64(len(composite))); err != nil {
		t.Fatalf("VerifyComposite: %v", err)
	}

	digest, err := m.CompositeDigest()
	if err != nil {
		t.Fatalf("CompositeDigest: %v", err)
	}

	// Recompute from the file alone: hash every segment of the composite at
	// the offset and size the layout gives it, rebuild the manifest from
	// those digests, and require the same layout digest.
	fromFile := func(e rootfsmanifest.Extent) rootfsmanifest.Blob {
		b := e.Blob
		sum := sha256.Sum256(composite[e.Offset : e.Offset+b.Size])
		b.SHA256 = "sha256:" + hex.EncodeToString(sum[:])
		return b
	}
	extents := m.Extents()
	layers := make([]rootfsmanifest.Blob, 0, len(m.Layers))
	for _, e := range extents[1 : len(extents)-1] {
		layers = append(layers, fromFile(e))
	}
	rebuilt, err := rootfsmanifest.New(m.ConverterID, fromFile(extents[0]), layers, fromFile(extents[len(extents)-1]))
	if err != nil {
		t.Fatalf("New (from file): %v", err)
	}
	rebuiltDigest, err := rebuilt.CompositeDigest()
	if err != nil {
		t.Fatalf("CompositeDigest (from file): %v", err)
	}
	if rebuiltDigest != digest {
		t.Fatalf("CompositeDigest from the file = %s, from the manifest = %s", rebuiltDigest, digest)
	}

	// A composite whose layer bytes differ hashes to a different layout.
	corrupted := append([]byte(nil), composite...)
	corrupted[extents[1].Offset] ^= 0xFF
	sum := sha256.Sum256(corrupted[extents[1].Offset : extents[1].Offset+extents[1].Blob.Size])
	layers[0].SHA256 = "sha256:" + hex.EncodeToString(sum[:])
	other, err := rootfsmanifest.New(m.ConverterID, fromFile(extents[0]), layers, fromFile(extents[len(extents)-1]))
	if err != nil {
		t.Fatalf("New (corrupted): %v", err)
	}
	otherDigest, err := other.CompositeDigest()
	if err != nil {
		t.Fatalf("CompositeDigest (corrupted): %v", err)
	}
	if otherDigest == digest {
		t.Fatal("a composite with different layer bytes has the same layout digest")
	}
}

func TestVerifyCompositeRejectsCorruptedBytes(t *testing.T) {
	composite, m := buildRealComposite(t)

	t.Run("flipped byte inside a blob", func(t *testing.T) {
		corrupted := append([]byte(nil), composite...)
		corrupted[4096+10] ^= 0xFF // one byte inside layer0
		if err := m.VerifyComposite(bytes.NewReader(corrupted), int64(len(corrupted))); !errors.Is(err, rootfsmanifest.ErrCompositeMismatch) {
			t.Fatalf("VerifyComposite = %v, want ErrCompositeMismatch", err)
		}
	})

	t.Run("non-zero padding", func(t *testing.T) {
		corrupted := append([]byte(nil), composite...)
		corrupted[len(corrupted)-1] = 1 // last padding byte
		if err := m.VerifyComposite(bytes.NewReader(corrupted), int64(len(corrupted))); !errors.Is(err, rootfsmanifest.ErrCompositeMismatch) {
			t.Fatalf("VerifyComposite = %v, want ErrCompositeMismatch", err)
		}
	})

	t.Run("wrong size", func(t *testing.T) {
		if err := m.VerifyComposite(bytes.NewReader(composite), int64(len(composite))-1); !errors.Is(err, rootfsmanifest.ErrCompositeMismatch) {
			t.Fatalf("VerifyComposite = %v, want ErrCompositeMismatch", err)
		}
		if err := m.VerifyComposite(bytes.NewReader(composite[:len(composite)-4096]), int64(len(composite))-4096); !errors.Is(err, rootfsmanifest.ErrCompositeMismatch) {
			t.Fatalf("VerifyComposite (truncated) = %v, want ErrCompositeMismatch", err)
		}
	})
}
