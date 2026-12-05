// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	s3driver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/s3"
)

// Without s3fs metadata, s3fs (mounted by the s3 plugin as root, no umask
// option) shows files as 0640 and directories as 0750, owned by root.
const (
	s3fsDefaultFileMode = 0o640
	s3fsDefaultDirMode  = 0o750
)

// s3fsBackend reads volumes created by the s3 volume plugin: one object per
// file under volumes/<volume_id>/ in the plugin's bucket, with s3fs metadata
// headers (x-amz-meta-mode/uid/gid/mtime/atime/ctime) when s3fs wrote them.
// Symlinks are reported as files.
type s3fsBackend struct {
	client *minio.Client
	bucket string
	prefix string
}

// newS3fsBackend serves only the plugin's default layout. Volumes created
// with their own bucket or credential reference keep that state in
// private_data, with credentials CubeMaster does not hold.
func newS3fsBackend(rec *models.VolumeRecord) (contentBackend, error) {
	state := strings.Trim(strings.TrimSpace(rec.PrivateData), `"/`)
	prefix := "volumes/" + rec.VolumeID
	if state != "" && state != prefix {
		return nil, errVolumeContentUnsupported
	}
	opts, err := s3PluginStore(rec.Driver)
	if err != nil {
		return nil, err
	}
	client, err := s3driver.NewClient(opts)
	if err != nil {
		return nil, err
	}
	return &s3fsBackend{client: client, bucket: opts.Bucket, prefix: prefix + "/"}, nil
}

// s3PluginStore reads the store the s3 volume plugin writes to from its own
// volume-s3.conf, found the way the plugin finds it: $CUBE_S3_CONFIG, else
// next to the plugin binary. The artifact store's CUBE_S3_* may point at a
// different bucket, or be unset (Helm with artifactStore.s3Backed=false).
func s3PluginStore(driver string) (s3driver.Options, error) {
	path := os.Getenv("CUBE_S3_CONFIG")
	if cfg := config.GetConfig(); path == "" && cfg != nil {
		for _, p := range cfg.VolumePlugins {
			if p.Name == driver && p.BinaryPath != "" {
				path = filepath.Join(filepath.Dir(p.BinaryPath), "volume-s3.conf")
			}
		}
	}
	raw, err := os.ReadFile(path)
	if path == "" || errors.Is(err, fs.ErrNotExist) {
		return s3driver.Options{}, errVolumeContentUnsupported
	}
	if err != nil {
		return s3driver.Options{}, err
	}
	v := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line, _, _ = strings.Cut(line, "#")
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(key), "export "))
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		v[key] = val
	}
	if v["CREDENTIALS"] == "instance_role" || v["ENDPOINT"] == "" || v["BUCKET"] == "" ||
		v["ACCESS_KEY_ID"] == "" || v["SECRET_ACCESS_KEY"] == "" {
		return s3driver.Options{}, errVolumeContentUnsupported
	}
	return s3driver.Options{
		Endpoint:        v["ENDPOINT"],
		AccessKeyID:     v["ACCESS_KEY_ID"],
		SecretAccessKey: v["SECRET_ACCESS_KEY"],
		Bucket:          v["BUCKET"],
		Region:          v["REGION"],
		AddressingStyle: v["ADDRESSING_STYLE"],
		PathStyle:       strings.Contains(v["S3FS_EXTRA_OPTS"], "use_path_request_style"),
	}, nil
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
		// The plugin's volumes/<id>/ marker carries the root's s3fs metadata
		// since #2335; older markers have none and get the defaults.
		info, err := b.client.StatObject(ctx, b.bucket, b.prefix, minio.StatObjectOptions{})
		if err != nil && s3fsErr(err) != errVolumeContentNotFound {
			return VolumeEntryStat{}, s3fsErr(err)
		}
		return s3fsEntry("", info, true), nil
	}
	info, err := b.client.StatObject(ctx, b.bucket, b.prefix+path, minio.StatObjectOptions{})
	if err == nil {
		return s3fsEntry(path, info, false), nil
	}
	if err = s3fsErr(err); err != errVolumeContentNotFound {
		return VolumeEntryStat{}, err
	}
	info, err = b.client.StatObject(ctx, b.bucket, b.prefix+path+"/", minio.StatObjectOptions{})
	if err == nil {
		return s3fsEntry(path, info, true), nil
	}
	if err = s3fsErr(err); err != errVolumeContentNotFound {
		return VolumeEntryStat{}, err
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
		if len(*out) >= volumeContentMaxEntries {
			return errVolumeContentTooMany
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
