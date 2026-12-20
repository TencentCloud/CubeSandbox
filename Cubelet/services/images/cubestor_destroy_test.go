// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package images

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	images "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func TestDestroyExt4ArtifactCubestorHooks(t *testing.T) {
	origDeactivate := storage.DeactivateCubestorImageVolume
	origDelete := storage.DeleteCubestorImageVolume
	defer func() {
		storage.DeactivateCubestorImageVolume = origDeactivate
		storage.DeleteCubestorImageVolume = origDelete
	}()

	svc := &service{}

	newRsp := func() *images.DestroyImageResponse {
		return &images.DestroyImageResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}}
	}

	t.Run("non-cubestor request never touches cubestor even if not ready", func(t *testing.T) {
		storage.DeactivateCubestorImageVolume = func(context.Context, string) error {
			t.Fatal("DeactivateCubestorImageVolume must not be called")
			return nil
		}
		storage.DeleteCubestorImageVolume = func(context.Context, string) error {
			return storage.ErrCubestorNotReady
		}
		rsp := svc.destroyExt4Artifact(context.Background(), &images.DestroyImageRequest{
			Spec: &images.ImageSpec{Image: "rfs-xfs-only"},
		}, newRsp())
		require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	})

	t.Run("deactivate_only calls DeactivateCubestorImageVolume without Delete", func(t *testing.T) {
		var deactivated string
		storage.DeactivateCubestorImageVolume = func(_ context.Context, vol string) error {
			deactivated = vol
			return nil
		}
		storage.DeleteCubestorImageVolume = func(context.Context, string) error {
			t.Fatal("DeleteCubestorImageVolume must not be called when deactivate_only=true")
			return nil
		}
		rsp := svc.destroyExt4Artifact(context.Background(), &images.DestroyImageRequest{
			Spec: &images.ImageSpec{
				Image: "rfs-cs-1",
				Annotations: map[string]string{
					constants.MasterAnnotationRootfsImageVolume:         "img-rfs-cs-1",
					constants.MasterAnnotationRootfsImageDeactivateOnly: "true",
				},
			},
		}, newRsp())
		require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
		require.Equal(t, "img-rfs-cs-1", deactivated)
	})

	t.Run("full delete calls DeleteCubestorImageVolume and maps busy to Conflict", func(t *testing.T) {
		storage.DeleteCubestorImageVolume = func(_ context.Context, vol string) error {
			require.Equal(t, "img-rfs-busy", vol)
			return fmt.Errorf("delete %s: %w", vol, storage.ErrCubestorBusy)
		}
		rsp := svc.destroyExt4Artifact(context.Background(), &images.DestroyImageRequest{
			Spec: &images.ImageSpec{
				Image: "rfs-busy",
				Annotations: map[string]string{
					constants.MasterAnnotationRootfsImageVolume: "img-rfs-busy",
				},
			},
		}, newRsp())
		require.Equal(t, errorcode.ErrorCode_Conflict, rsp.Ret.RetCode)
	})

	t.Run("unstructured busy text maps to Unknown rather than Conflict", func(t *testing.T) {
		storage.DeleteCubestorImageVolume = func(_ context.Context, vol string) error {
			require.Equal(t, "img-rfs-text-busy", vol)
			return errors.New("volume is mapped to a device")
		}
		rsp := svc.destroyExt4Artifact(context.Background(), &images.DestroyImageRequest{
			Spec: &images.ImageSpec{
				Image: "rfs-text-busy",
				Annotations: map[string]string{
					constants.MasterAnnotationRootfsImageVolume: "img-rfs-text-busy",
				},
			},
		}, newRsp())
		require.Equal(t, errorcode.ErrorCode_Unknown, rsp.Ret.RetCode)
	})

	t.Run("ErrCubestorNotConfigured reports marker while returning Success", func(t *testing.T) {
		storage.DeactivateCubestorImageVolume = func(context.Context, string) error {
			return storage.ErrCubestorNotConfigured
		}
		rsp := svc.destroyExt4Artifact(context.Background(), &images.DestroyImageRequest{
			Spec: &images.ImageSpec{
				Image: "rfs-mixed",
				Annotations: map[string]string{
					constants.MasterAnnotationRootfsImageVolume:         "img-rfs-mixed",
					constants.MasterAnnotationRootfsImageDeactivateOnly: "true",
				},
			},
		}, newRsp())
		require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
		require.Equal(t, constants.DestroyImageCubestorNotConfiguredMsg, rsp.Ret.RetMsg)
	})
}
