// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package server implements VolumeControllerService for the JuiceFS volume
// plugin. It is stateless: every directory path is derived from the volume ID,
// so any replica can serve any unary RPC.
package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tencentcloud/CubeSandbox/examples/volume/juicefs/controller/internal/webdav"
)

// DirStore is the filesystem operations the controller needs from JuiceFS.
type DirStore interface {
	Mkdir(ctx context.Context, path string) error
	RemoveAll(ctx context.Context, path string) error
}

// Matches the plugin script's validate_volume_id so every ID CubeAPI/CubeMaster
// accepts can be served here, and path traversal is rejected.
var volumeIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Server implements the CubeMaster Controller hooks for driver "juicefs".
type Server struct {
	vpb.UnimplementedVolumeControllerServiceServer
	store DirStore
}

// New returns a controller server backed by store.
func New(store DirStore) *Server { return &Server{store: store} }

func validateVolumeID(id string) error {
	if !volumeIDRE.MatchString(id) || id == "." || id == ".." {
		return status.Errorf(codes.InvalidArgument, "invalid volume id: %q", id)
	}
	return nil
}

func volumeDir(volumeID string) string {
	return "/volumes/" + volumeID + "/"
}

func storeError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	var statusErr *webdav.StatusError
	if errors.As(err, &statusErr) {
		return status.Errorf(codes.Internal, "%s: %v", op, err)
	}
	return status.Errorf(codes.Unavailable, "%s: %v", op, err)
}

// Create makes sure /volumes/ and /volumes/<id>/ exist in the file system.
// Both MKCOL calls are idempotent, so concurrent or repeated Create for the
// same volume succeeds.
func (s *Server) Create(ctx context.Context, req *vpb.CreateRequest) (*vpb.CreateResponse, error) {
	id := req.GetVolumeId()
	if err := validateVolumeID(id); err != nil {
		return nil, err
	}
	if err := s.store.Mkdir(ctx, "/volumes/"); err != nil {
		return nil, storeError("ensure /volumes/", err)
	}
	if err := s.store.Mkdir(ctx, volumeDir(id)); err != nil {
		return nil, storeError(fmt.Sprintf("create volume dir %q", id), err)
	}
	return &vpb.CreateResponse{
		Token:       "",
		PrivateData: "volumes/" + id + "/",
	}, nil
}

// Destroy recursively removes /volumes/<id>/ in a single WebDAV DELETE. A
// missing directory is success, so retries are safe.
func (s *Server) Destroy(ctx context.Context, req *vpb.DestroyRequest) (*vpb.DestroyResponse, error) {
	id := req.GetVolumeId()
	if err := validateVolumeID(id); err != nil {
		return nil, err
	}
	if err := s.store.RemoveAll(ctx, volumeDir(id)); err != nil {
		return nil, storeError(fmt.Sprintf("destroy volume dir %q", id), err)
	}
	return &vpb.DestroyResponse{}, nil
}
