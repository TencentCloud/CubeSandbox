// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPresignRootfsObjectGetURLRejectsNonErofsKeys(t *testing.T) {
	for _, key := range []string{"", "ext4/art-1.ext4", "../escape/erofs/x.erofs.zst", "erofs/layers/conv/x.tar"} {
		_, err := presignRootfsObjectGetURL(context.Background(), key)
		require.Error(t, err)
		require.NotErrorIs(t, err, errS3PresignNotConfigured,
			"a malformed key must fail its own validation, not fall through to the store-unconfigured error")
	}
}

func TestPresignRootfsObjectGetURLAcceptsWellFormedKeyPastValidation(t *testing.T) {
	// No artifact store is configured in this test process, so a
	// well-formed key reaches the "store unconfigured" branch -- proving
	// the key shape passed IsObjectKey and the function did not reject it
	// on format grounds.
	_, err := presignRootfsObjectGetURL(context.Background(), "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst")
	require.True(t, errors.Is(err, errS3PresignNotConfigured) || err == nil)
}

func TestPublicPresignRootfsObjectGetURLDelegatesToSeam(t *testing.T) {
	old := presignRootfsObjectGetURL
	t.Cleanup(func() { presignRootfsObjectGetURL = old })
	calledWith := ""
	presignRootfsObjectGetURL = func(context.Context, string) (string, error) {
		calledWith = "called"
		return "https://example.invalid/signed", nil
	}
	url, err := PresignRootfsObjectGetURL(context.Background(), "erofs/layers/conv-1/x.erofs.zst")
	require.NoError(t, err)
	require.Equal(t, "https://example.invalid/signed", url)
	require.Equal(t, "called", calledWith)
}
