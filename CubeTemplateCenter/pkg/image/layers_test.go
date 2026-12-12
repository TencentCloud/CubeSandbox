// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

// layerUncompressedBytes reads a v1.Layer's uncompressed tar fully.
func layerUncompressedBytes(t *testing.T, l v1.Layer) []byte {
	t.Helper()
	rc, err := l.Uncompressed()
	if err != nil {
		t.Fatalf("Uncompressed: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read uncompressed layer: %v", err)
	}
	return b
}

func sourceLayerBytes(t *testing.T, sl SourceLayer) []byte {
	t.Helper()
	rc, err := sl.Open(context.Background())
	if err != nil {
		t.Fatalf("SourceLayer.Open: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read SourceLayer: %v", err)
	}
	return b
}

func TestImageLayersFromOCILayout(t *testing.T) {
	img, err := random.Image(256, 2)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "layout")
	if _, err := layout.Write(dir, empty.Index); err != nil {
		t.Fatalf("layout.Write: %v", err)
	}
	path, err := layout.FromPath(dir)
	if err != nil {
		t.Fatalf("layout.FromPath: %v", err)
	}
	if err := path.AppendImage(img); err != nil {
		t.Fatalf("AppendImage: %v", err)
	}

	loaded, err := ociLayoutImage(dir)
	if err != nil {
		t.Fatalf("ociLayoutImage: %v", err)
	}
	layers, err := imageLayers(loaded, false, nil)
	if err != nil {
		t.Fatalf("imageLayers: %v", err)
	}

	origLayers, err := img.Layers()
	if err != nil {
		t.Fatalf("img.Layers: %v", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("img.ConfigFile: %v", err)
	}
	if len(layers) != len(origLayers) || len(layers) != 2 {
		t.Fatalf("got %d layers, want 2", len(layers))
	}
	for i, sl := range layers {
		if sl.DiffID() != cfg.RootFS.DiffIDs[i].String() {
			t.Fatalf("layer %d diffID = %q, want %q", i, sl.DiffID(), cfg.RootFS.DiffIDs[i].String())
		}
		want := layerUncompressedBytes(t, origLayers[i])
		got := sourceLayerBytes(t, sl)
		if !bytes.Equal(got, want) {
			t.Fatalf("layer %d uncompressed bytes do not match the original layer", i)
		}
	}
}

func TestOCILayoutImageRejectsMultipleManifests(t *testing.T) {
	imgA, err := random.Image(128, 1)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	imgB, err := random.Image(128, 1)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "layout")
	if _, err := layout.Write(dir, empty.Index); err != nil {
		t.Fatalf("layout.Write: %v", err)
	}
	path, err := layout.FromPath(dir)
	if err != nil {
		t.Fatalf("layout.FromPath: %v", err)
	}
	if err := path.AppendImage(imgA); err != nil {
		t.Fatalf("AppendImage A: %v", err)
	}
	if err := path.AppendImage(imgB); err != nil {
		t.Fatalf("AppendImage B: %v", err)
	}
	if _, err := ociLayoutImage(dir); err == nil {
		t.Fatal("ociLayoutImage with two manifests must fail")
	}
}

func TestOpenLayeredImageNativeMode(t *testing.T) {
	img, err := random.Image(256, 3)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	origLayers, err := img.Layers()
	if err != nil {
		t.Fatalf("img.Layers: %v", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("img.ConfigFile: %v", err)
	}

	source := &PreparedSource{
		LocalRef:    "docker.io/library/test-native:latest",
		ExportMode:  ExportModeNative,
		nativeImage: img,
	}
	li, err := OpenLayeredImage(context.Background(), source, t.TempDir())
	if err != nil {
		t.Fatalf("OpenLayeredImage (native): %v", err)
	}
	defer li.Close()

	if len(li.Layers) != 3 {
		t.Fatalf("got %d layers, want 3", len(li.Layers))
	}
	for i, sl := range li.Layers {
		if sl.DiffID() != cfg.RootFS.DiffIDs[i].String() {
			t.Fatalf("layer %d diffID = %q, want %q", i, sl.DiffID(), cfg.RootFS.DiffIDs[i].String())
		}
		want := layerUncompressedBytes(t, origLayers[i])
		got := sourceLayerBytes(t, sl)
		if !bytes.Equal(got, want) {
			t.Fatalf("native layer %d uncompressed bytes do not match the original layer", i)
		}
	}
}

func TestOpenLayeredImageDockerModeUnsupported(t *testing.T) {
	source := &PreparedSource{
		LocalRef:   "docker.io/library/test-docker:latest",
		ExportMode: ExportModeDocker,
	}
	_, err := OpenLayeredImage(context.Background(), source, t.TempDir())
	if !errors.Is(err, ErrNoPerLayerAccess) {
		t.Fatalf("OpenLayeredImage (docker mode) err = %v, want ErrNoPerLayerAccess", err)
	}
}

func TestOpenLayeredImageNilSource(t *testing.T) {
	if _, err := OpenLayeredImage(context.Background(), nil, t.TempDir()); err == nil {
		t.Fatal("OpenLayeredImage(nil source) must fail")
	}
}

func TestSupportsPerLayerAccess(t *testing.T) {
	cases := []struct {
		mode ExportMode
		want bool
	}{
		{ExportModeNative, true},
		{ExportModeDockerless, true},
		{ExportModeDocker, false},
		{ExportMode("unknown"), false},
	}
	for _, c := range cases {
		if got := SupportsPerLayerAccess(c.mode); got != c.want {
			t.Errorf("SupportsPerLayerAccess(%q) = %v, want %v", c.mode, got, c.want)
		}
	}
}

// sanity: tar bytes produced by random.Image layers are a real uncompressed
// tar stream (not just random bytes), confirming sourceLayerBytes reads the
// same format a layered EROFS build would convert.
func TestImageLayersProduceValidTar(t *testing.T) {
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatalf("random.Image: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "layout")
	if _, err := layout.Write(dir, empty.Index); err != nil {
		t.Fatalf("layout.Write: %v", err)
	}
	path, err := layout.FromPath(dir)
	if err != nil {
		t.Fatalf("layout.FromPath: %v", err)
	}
	if err := path.AppendImage(img); err != nil {
		t.Fatalf("AppendImage: %v", err)
	}
	loaded, err := ociLayoutImage(dir)
	if err != nil {
		t.Fatalf("ociLayoutImage: %v", err)
	}
	layers, err := imageLayers(loaded, false, nil)
	if err != nil {
		t.Fatalf("imageLayers: %v", err)
	}
	rc, err := layers[0].Open(context.Background())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil && err != io.EOF {
		t.Fatalf("parse layer as tar: %v", err)
	}
}
