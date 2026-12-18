// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/examples/volume/juicefs/controller/internal/webdav"
)

type fakeStore struct {
	calls   []string
	mkdir   func(ctx context.Context, path string) error
	remove  func(ctx context.Context, path string) error
}

func (f *fakeStore) Mkdir(ctx context.Context, path string) error {
	f.calls = append(f.calls, "mkdir "+path)
	if f.mkdir != nil {
		return f.mkdir(ctx, path)
	}
	return nil
}

func (f *fakeStore) RemoveAll(ctx context.Context, path string) error {
	f.calls = append(f.calls, "remove "+path)
	if f.remove != nil {
		return f.remove(ctx, path)
	}
	return nil
}

func TestCreate(t *testing.T) {
	store := &fakeStore{}
	resp, err := New(store).Create(context.Background(), &vpb.CreateRequest{VolumeId: "vol-1", Name: "vol-1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if resp.GetPrivateData() != "volumes/vol-1/" {
		t.Fatalf("private_data = %q, want volumes/vol-1/", resp.GetPrivateData())
	}
	if resp.GetToken() != "" {
		t.Fatalf("token = %q, want empty", resp.GetToken())
	}
	want := []string{"mkdir /volumes/", "mkdir /volumes/vol-1/"}
	if strings.Join(store.calls, ";") != strings.Join(want, ";") {
		t.Fatalf("calls = %v, want %v", store.calls, want)
	}
}

func TestCreateIsRepeatable(t *testing.T) {
	store := &fakeStore{}
	s := New(store)
	for i := 0; i < 2; i++ {
		if _, err := s.Create(context.Background(), &vpb.CreateRequest{VolumeId: "vol-1"}); err != nil {
			t.Fatalf("Create #%d: %v", i+1, err)
		}
	}
	if len(store.calls) != 4 {
		t.Fatalf("calls = %v, want two ensure+mkdir pairs", store.calls)
	}
}

func TestCreateErrors(t *testing.T) {
	t.Run("status error becomes internal", func(t *testing.T) {
		store := &fakeStore{mkdir: func(ctx context.Context, path string) error {
			if path == "/volumes/" {
				return nil
			}
			return &webdav.StatusError{Method: "MKCOL", Path: path, Code: 403, Body: "denied"}
		}}
		_, err := New(store).Create(context.Background(), &vpb.CreateRequest{VolumeId: "v"})
		if status.Code(err) != codes.Internal {
			t.Fatalf("code = %v, want Internal (%v)", status.Code(err), err)
		}
	})
	t.Run("transport error becomes unavailable", func(t *testing.T) {
		store := &fakeStore{mkdir: func(ctx context.Context, path string) error {
			return errors.New("connection refused")
		}}
		_, err := New(store).Create(context.Background(), &vpb.CreateRequest{VolumeId: "v"})
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
		}
	})
	t.Run("canceled context preserved", func(t *testing.T) {
		store := &fakeStore{mkdir: func(ctx context.Context, path string) error {
			return context.Canceled
		}}
		_, err := New(store).Create(context.Background(), &vpb.CreateRequest{VolumeId: "v"})
		if status.Code(err) != codes.Canceled {
			t.Fatalf("code = %v, want Canceled (%v)", status.Code(err), err)
		}
	})
}

func TestDestroy(t *testing.T) {
	store := &fakeStore{}
	if _, err := New(store).Destroy(context.Background(), &vpb.DestroyRequest{VolumeId: "vol-1"}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(store.calls) != 1 || store.calls[0] != "remove /volumes/vol-1/" {
		t.Fatalf("calls = %v, want one remove /volumes/vol-1/", store.calls)
	}
}

func TestDestroyError(t *testing.T) {
	store := &fakeStore{remove: func(ctx context.Context, path string) error {
		return &webdav.StatusError{Method: "DELETE", Path: path, Code: 403}
	}}
	_, err := New(store).Destroy(context.Background(), &vpb.DestroyRequest{VolumeId: "v"})
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal (%v)", status.Code(err), err)
	}
}

func TestVolumeIDValidation(t *testing.T) {
	invalid := []string{"", ".", "..", "a/b", "a b", "../x", strings.Repeat("a", 129), "v\x00"}
	for _, id := range invalid {
		store := &fakeStore{}
		s := New(store)
		if _, err := s.Create(context.Background(), &vpb.CreateRequest{VolumeId: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("Create(%q) code = %v, want InvalidArgument", id, status.Code(err))
		}
		if _, err := s.Destroy(context.Background(), &vpb.DestroyRequest{VolumeId: id}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("Destroy(%q) code = %v, want InvalidArgument", id, status.Code(err))
		}
		if len(store.calls) != 0 {
			t.Errorf("invalid id %q reached the store: %v", id, store.calls)
		}
	}

	valid := []string{"a", "A-b_c.1", strings.Repeat("a", 128)}
	for _, id := range valid {
		store := &fakeStore{}
		if _, err := New(store).Create(context.Background(), &vpb.CreateRequest{VolumeId: id}); err != nil {
			t.Errorf("Create(%q): %v", id, err)
		}
	}
}

func TestPresignUnimplemented(t *testing.T) {
	_, err := New(&fakeStore{}).Presign(context.Background(), &vpb.PresignRequest{VolumeId: "v"})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("code = %v, want Unimplemented", status.Code(err))
	}
}
