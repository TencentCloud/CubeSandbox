// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package s3store uploads, stats, and deletes template rootfs artifacts
// through pkgs/blobstore.
package s3store

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	fsdriver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/fs"
	s3driver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/s3"
)

// Config holds S3/MinIO or fs connection parameters.
type Config struct {
	Driver          string // "s3" (default) or "fs"
	Endpoint        string
	Bucket          string
	AccessKey       string
	SecretKey       string
	Region          string
	UsePathStyle    bool
	AddressingStyle string
	UseSSL          bool
	PresignExpiry   time.Duration
	ArtifactPrefix  string
	FSRoot          string
}

// DefaultPresignExpiry is the default presigned URL validity (7 days, the
// maximum allowed by AWS SigV4).
const DefaultPresignExpiry = 7 * 24 * time.Hour

// Client wraps a blobstore.Store for template artifacts.
type Client struct {
	cfg   Config
	store blobstore.Store
}

// NewClient creates a new artifact store client.
func NewClient(cfg Config) (*Client, error) {
	if cfg.PresignExpiry <= 0 {
		cfg.PresignExpiry = DefaultPresignExpiry
	}
	cfg.Driver = normalizeDriver(cfg.Driver)
	st, err := openConfiguredStore(cfg)
	if err != nil {
		return nil, err
	}
	// fs must Prepare (dirs, rename probe, signer). s3 Prepare talks to the
	// bucket; keep today's lazy connect so a fully-specified config still
	// constructs a client when the endpoint is unreachable.
	if cfg.Driver == "fs" {
		if err := st.Prepare(context.Background()); err != nil {
			_ = st.Close()
			return nil, err
		}
	}
	return &Client{cfg: cfg, store: st}, nil
}

func normalizeDriver(driver string) string {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == "" {
		return "s3"
	}
	return driver
}

func openConfiguredStore(cfg Config) (blobstore.Store, error) {
	switch cfg.Driver {
	case "fs":
		root := strings.TrimSpace(cfg.FSRoot)
		if root == "" {
			return nil, fmt.Errorf("fs root is required")
		}
		return blobstore.Open(context.Background(), fsdriver.Options{
			Root: root,
			Sync: fsdriver.SyncAlways,
		}.Config(root, strings.Trim(cfg.ArtifactPrefix, "/")))
	case "s3":
		if strings.TrimSpace(cfg.Endpoint) == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
			return nil, fmt.Errorf("s3 endpoint, bucket, and credentials are required")
		}
		useSSL := cfg.UseSSL
		return blobstore.Open(context.Background(), s3driver.Options{
			Endpoint:           cfg.Endpoint,
			AccessKeyID:        cfg.AccessKey,
			SecretAccessKey:    cfg.SecretKey,
			Bucket:             cfg.Bucket,
			Region:             cfg.Region,
			PathStyle:          cfg.UsePathStyle,
			AddressingStyle:    cfg.AddressingStyle,
			UseSSL:             &useSSL,
			PresignExpiry:      cfg.PresignExpiry,
			AttachmentBasename: true,
		}.Config(strings.Trim(cfg.ArtifactPrefix, "/")))
	default:
		return nil, fmt.Errorf("unknown artifact store driver %q", cfg.Driver)
	}
}

// ObjectKey returns the user key (artifactID.ext4). The store prefix is applied by blobstore.
func (c *Client) ObjectKey(artifactID string) string {
	return blobstore.ArtifactExt4Key("", artifactID)
}

// FullObjectKey is the on-backend key including the configured prefix.
func (c *Client) FullObjectKey(artifactID string) string {
	return blobstore.ArtifactExt4Key(c.cfg.ArtifactPrefix, artifactID)
}

// StepUpload is the build step reported while Upload reads the local file.
const StepUpload = basetypes.BuildStepUpload

// Upload uploads a local ext4 file and returns the object key and the SHA-256
// the store computed over the uploaded bytes.
// sha256 is optional; when set it is verified and written as UserMetadata on
// the original PUT.
func (c *Client) Upload(ctx context.Context, artifactID, localPath, sha256 string) (string, string, error) {
	key := c.ObjectKey(artifactID)
	f, err := os.Open(localPath)
	if err != nil {
		return "", "", fmt.Errorf("open %s: %w", localPath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("stat %s: %w", localPath, err)
	}
	info, err := c.store.Put(ctx, key, buildstep.Reader(ctx, StepUpload, f, st.Size()), blobstore.PutOptions{
		ContentType: "application/octet-stream",
		Size:        st.Size(),
		SHA256:      sha256,
	})
	if err != nil {
		return "", "", fmt.Errorf("put object %s: %w", key, err)
	}
	return c.FullObjectKey(artifactID), info.SHA256, nil
}

// PresignedGetURL generates a download URL for the artifact.
func (c *Client) PresignedGetURL(ctx context.Context, artifactID string) (string, error) {
	return c.store.SignedGetURL(ctx, c.ObjectKey(artifactID), c.cfg.PresignExpiry)
}

// Delete removes the artifact object.
func (c *Client) Delete(ctx context.Context, artifactID string) error {
	return c.store.Delete(ctx, c.ObjectKey(artifactID))
}

// DeleteKey removes the object stored under a user key (the store adds its
// prefix). Removing an object that does not exist succeeds.
func (c *Client) DeleteKey(ctx context.Context, key string) error {
	if err := blobstore.ValidateKey(key); err != nil {
		return fmt.Errorf("delete object %q: %w", key, err)
	}
	if err := c.store.Delete(ctx, key); err != nil && !blobstore.IsNotExist(err) {
		return err
	}
	return nil
}

// PutKeyIfNotExists stores size bytes from r under a user key (the store
// adds its prefix) unless the key already holds an object, in which case it
// fails with an error blobstore.IsAlreadyExists recognizes. sha256 (hex) is
// optional; when set it is verified and recorded with the object.
func (c *Client) PutKeyIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha256 string) (blobstore.ObjectInfo, error) {
	if err := blobstore.ValidateKey(key); err != nil {
		return blobstore.ObjectInfo{}, fmt.Errorf("put object %q: %w", key, err)
	}
	return c.store.Put(ctx, key, r, blobstore.PutOptions{
		ContentType:       "application/octet-stream",
		Size:              size,
		SHA256:            sha256,
		IfNotExists:       true,
		CancelWithContext: true,
	})
}

// GetKey opens the object stored under a user key. A missing object fails
// with an error blobstore.IsNotExist recognizes.
func (c *Client) GetKey(ctx context.Context, key string) (*blobstore.Object, error) {
	if err := blobstore.ValidateKey(key); err != nil {
		return nil, fmt.Errorf("get object %q: %w", key, err)
	}
	return c.store.Get(ctx, key, blobstore.GetOptions{})
}

// StatKey describes the object stored under a user key. A missing object
// fails with an error blobstore.IsNotExist recognizes.
func (c *Client) StatKey(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	if err := blobstore.ValidateKey(key); err != nil {
		return blobstore.ObjectInfo{}, fmt.Errorf("stat object %q: %w", key, err)
	}
	return c.store.Stat(ctx, key)
}

// Stat checks whether the artifact object exists.
func (c *Client) Stat(ctx context.Context, artifactID string) (bool, error) {
	_, err := c.store.Stat(ctx, c.ObjectKey(artifactID))
	if err != nil {
		if blobstore.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// BackendName returns s3 or fs.
func (c *Client) BackendName() string {
	return normalizeDriver(c.cfg.Driver)
}
