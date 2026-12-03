// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"io"
	"net/http"
	pathpkg "path"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/configenv"
	s3driver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/s3"
)

// Without s3fs metadata, s3fs (mounted by the s3 plugin as root, no umask
// option) shows files as 0640 and directories as 0750, owned by root.
const (
	s3fsDefaultFileMode = 0o640
	s3fsDefaultDirMode  = 0o750
)

// s3fsBackend reads volumes created by the s3 volume plugin: one object per
// file under volumes/<volume_id>/ in the CUBE_S3_* bucket, with s3fs metadata
// headers (x-amz-meta-mode/uid/gid/mtime/atime/ctime) when s3fs wrote them.
// Symlinks are reported as files.
type s3fsBackend struct {
	client *minio.Client
	bucket string
	prefix string
}

// newS3fsBackend serves only the plugin's default layout. Volumes created
// with their own bucket or credential reference keep that state in
// private_data, which CubeMaster cannot read with CUBE_S3_* credentials.
func newS3fsBackend(rec *models.VolumeRecord) (contentBackend, error) {
	state := strings.Trim(strings.TrimSpace(rec.PrivateData), `"/`)
	prefix := "volumes/" + rec.VolumeID
	if state != "" && state != prefix {
		return nil, errVolumeContentUnsupported
	}
	cfg := configenv.ParseArtifactS3()
	if !cfg.Enabled {
		return nil, errVolumeContentUnsupported
	}
	client, err := s3driver.NewClient(cfg.Options())
	if err != nil {
		return nil, err
	}
	return &s3fsBackend{client: client, bucket: cfg.Bucket, prefix: prefix + "/"}, nil
}

func (b *s3fsBackend) Open(ctx context.Context, path string) (io.ReadCloser, int64, error) {
	if path == "" {
		return nil, 0, errVolumeContentNotFound
	}
	obj, err := b.client.GetObject(ctx, b.bucket, b.prefix+path, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, s3fsErr(err)
	}
	info, err := obj.Stat()
	if err != nil {
		obj.Close()
		return nil, 0, s3fsErr(err)
	}
	return obj, info.Size, nil
}

func (b *s3fsBackend) Stat(ctx context.Context, path string) (VolumeEntryStat, error) {
	if path == "" {
		return s3fsEntry("", minio.ObjectInfo{}, true), nil
	}
	info, err := b.client.StatObject(ctx, b.bucket, b.prefix+path, minio.StatObjectOptions{})
	if err == nil {
		return s3fsEntry(path, info, false), nil
	}
	if err = s3fsErr(err); err != errVolumeContentNotFound {
		return VolumeEntryStat{}, err
	}
	if info, err := b.client.StatObject(ctx, b.bucket, b.prefix+path+"/", minio.StatObjectOptions{}); err == nil {
		return s3fsEntry(path, info, true), nil
	}
	for obj := range b.client.ListObjects(ctx, b.bucket, minio.ListObjectsOptions{Prefix: b.prefix + path + "/", MaxKeys: 1}) {
		if obj.Err != nil {
			return VolumeEntryStat{}, s3fsErr(obj.Err)
		}
		return s3fsEntry(path, minio.ObjectInfo{}, true), nil
	}
	return VolumeEntryStat{}, errVolumeContentNotFound
}

func (b *s3fsBackend) List(ctx context.Context, path string, depth int) ([]VolumeEntryStat, error) {
	if path != "" {
		st, err := b.Stat(ctx, path)
		if err != nil {
			return nil, err
		}
		if st.Type != "directory" {
			return nil, errVolumeContentNotDir
		}
	}
	out := []VolumeEntryStat{}
	return out, b.list(ctx, path, depth, &out)
}

func (b *s3fsBackend) list(ctx context.Context, dir string, depth int, out *[]VolumeEntryStat) error {
	prefix := b.prefix
	if dir != "" {
		prefix += dir + "/"
	}
	// WithMetadata returns s3fs metadata in listings on MinIO; other S3
	// services ignore it and list entries fall back to s3fs defaults.
	for obj := range b.client.ListObjects(ctx, b.bucket, minio.ListObjectsOptions{Prefix: prefix, WithMetadata: true}) {
		if obj.Err != nil {
			return s3fsErr(obj.Err)
		}
		if obj.Key == prefix {
			continue
		}
		rel := strings.TrimPrefix(obj.Key, b.prefix)
		if !strings.HasSuffix(rel, "/") {
			*out = append(*out, s3fsEntry(rel, obj, false))
			continue
		}
		rel = strings.TrimSuffix(rel, "/")
		*out = append(*out, s3fsEntry(rel, obj, true))
		if depth > 1 {
			if err := b.list(ctx, rel, depth-1, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// s3fsEntry builds an entry the way s3fs presents the object: owner, mode
// and times come from s3fs metadata when present, otherwise from s3fs's
// defaults (atime and ctime then equal mtime).
func s3fsEntry(rel string, info minio.ObjectInfo, dir bool) VolumeEntryStat {
	st := VolumeEntryStat{Name: pathpkg.Base("/" + rel), Type: "file", Path: "/" + rel, Size: info.Size,
		Mode: s3fsDefaultFileMode, Mtime: info.LastModified.UTC()}
	if rel == "" {
		st.Name = ""
	}
	if dir {
		st.Type, st.Size, st.Mode = "directory", 0, s3fsDefaultDirMode
	}
	if mode, ok := s3fsMetaUint(info, "Mode"); ok {
		st.Mode = mode & 0o7777
	}
	if uid, ok := s3fsMetaUint(info, "Uid"); ok {
		st.UID = uid
	}
	if gid, ok := s3fsMetaUint(info, "Gid"); ok {
		st.GID = gid
	}
	if t, ok := s3fsMetaTime(info, "Mtime"); ok {
		st.Mtime = t
	}
	if st.Mtime.IsZero() {
		st.Mtime = time.Unix(0, 0).UTC()
	}
	st.Atime, st.Ctime = st.Mtime, st.Mtime
	if t, ok := s3fsMetaTime(info, "Atime"); ok {
		st.Atime = t
	}
	if t, ok := s3fsMetaTime(info, "Ctime"); ok {
		st.Ctime = t
	}
	return st
}

// s3fsMeta reads an x-amz-meta-* value from a stat (Metadata) or a listing
// (UserMetadata, keyed with or without the prefix).
func s3fsMeta(info minio.ObjectInfo, name string) string {
	if v := info.Metadata.Get("X-Amz-Meta-" + name); v != "" {
		return v
	}
	for k, v := range info.UserMetadata {
		if strings.EqualFold(strings.TrimPrefix(strings.ToLower(k), "x-amz-meta-"), name) {
			return v
		}
	}
	return ""
}

func s3fsMetaUint(info minio.ObjectInfo, name string) (uint32, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(s3fsMeta(info, name)), 10, 32)
	return uint32(v), err == nil
}

func s3fsMetaTime(info minio.ObjectInfo, name string) (time.Time, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s3fsMeta(info, name)), 64)
	if err != nil || v <= 0 {
		return time.Time{}, false
	}
	sec := int64(v)
	return time.Unix(sec, int64((v-float64(sec))*1e9)).UTC(), true
}

func s3fsErr(err error) error {
	if resp := minio.ToErrorResponse(err); resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey" {
		return errVolumeContentNotFound
	}
	return err
}
