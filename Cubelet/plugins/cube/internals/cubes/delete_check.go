// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubes

import (
	"context"
	"errors"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cdp"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

func (l *local) registerCDPDeleteHooks() {

	user := &userDeleteCubeboxChecker{l: l}
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeCubebox, user)
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeStorage, user)

	vm := &vmExistDeleteCubeboxChecker{l: l}
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeCubebox, vm)
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeStorage, vm)

	template := &templateDeleteHook{l: l}
	cdp.RegisterDeleteProtectionHook(cdp.ResourceCubeRunTemplate, template)

	baseBlock := &baseBlockDeleteHook{l: l}
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeStorageBaseBlock, baseBlock)

	cubeboxImage := &cubeboxImageDeleteHook{l: l}
	cdp.RegisterDeleteProtectionHook(cdp.ResourceDeleteProtectionTypeImage, cubeboxImage)
}

type userDeleteCubeboxChecker struct {
	l *local
}

var _ cdp.DeleteProtectionHook = &userDeleteCubeboxChecker{}

func (u *userDeleteCubeboxChecker) Name() string {
	return "user-define-delete-cubebox-checker"
}

func (u *userDeleteCubeboxChecker) PostDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	return nil
}

func (u *userDeleteCubeboxChecker) PreDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	cb, err := u.l.Get(ctx, opt.ID)
	if err != nil {
		if errors.Is(err, utils.ErrorKeyNotFound) {
			return nil
		}
		return err
	}
	if cb.UserMarkDeletedTime != nil {
		return nil
	}
	return fmt.Errorf("cubebox %s is not marked as deleted by user", opt.ID)
}

type vmExistDeleteCubeboxChecker struct {
	l *local
}

func (v *vmExistDeleteCubeboxChecker) Name() string {
	return "vm-exist-delete-cubebox-checker"
}

func (v *vmExistDeleteCubeboxChecker) PostDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	return nil
}

func (v *vmExistDeleteCubeboxChecker) PreDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	cb, _ := v.l.Get(ctx, opt.ID)
	if cb == nil {
		return nil
	}
	if cb.GetStatus() != nil {
		pid := cb.GetStatus().Get().Pid
		if pid != 0 {
			// A bare kill(pid, 0) reports an unreaped zombie as exist and
			// cannot rule out a recycled number, so a delete allowed on that
			// answer could free the tap/IPs/volumes of a still-owned shim.
			// When the endpoint pins this pid to one incarnation via
			// PidStartTime, the /proc-backed identity is the authoritative
			// answer: zombie reads as gone, unknown /proc read reads as still
			// held, and a recycled number never matches. Refuse unless it is
			// proven gone. Records written before PidStartTime existed fall
			// back to the bare probe.
			stillHeld := false
			if cb.Endpoint.Pid == pid && cb.Endpoint.PidStartTime != 0 {
				stillHeld = utils.ProcessIdentity{Pid: int(pid), StartTime: cb.Endpoint.PidStartTime}.Status() != utils.LivenessGone
			} else {
				stillHeld = utils.ProcessExists(ctx, int(pid))
			}
			if stillHeld {
				return fmt.Errorf("cubebox %s process %d still exists, do not delete it", cb.ID, pid)
			}
		}
	}
	return nil
}

var _ cdp.DeleteProtectionHook = &vmExistDeleteCubeboxChecker{}

type templateDeleteHook struct {
	l *local
}

func (t *templateDeleteHook) Name() string {
	return "cubebox-template-delete-hook"
}

func (t *templateDeleteHook) PreDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	cbs, err := t.l.cubeboxStore.GetCubeboxByTemplateID(opt.ID)
	if err != nil {
		return fmt.Errorf("failed to get cubebox by template id %s: %w", opt.ID, err)
	}
	if len(cbs) > 0 {
		return fmt.Errorf("cubebox exist, should not delete template %s", opt.ID)
	}
	return nil
}

func (t *templateDeleteHook) PostDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	return nil
}

var _ cdp.DeleteProtectionHook = &templateDeleteHook{}

type baseBlockDeleteHook struct {
	l *local
}

func (b *baseBlockDeleteHook) Name() string {
	return "cubebox-base-block-delete-hook"
}

func (b *baseBlockDeleteHook) PostDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	return nil
}

func (b *baseBlockDeleteHook) PreDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	cbs, err := b.l.cubeboxStore.GetCubeboxByBaseBlockID(opt.ID)
	if err != nil {
		return fmt.Errorf("failed to get cubebox by base block id %s: %w", opt.ID, err)
	}
	if len(cbs) > 0 {
		return fmt.Errorf("%d cubebox exist, should not delete base block %s", len(cbs), opt.ID)
	}
	return nil
}

var _ cdp.DeleteProtectionHook = &baseBlockDeleteHook{}

type cubeboxImageDeleteHook struct {
	l *local
}

func (i *cubeboxImageDeleteHook) Name() string {
	return "cubebox-used-image-delete-hook"
}

func (i *cubeboxImageDeleteHook) PostDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {

	return nil
}

func (i *cubeboxImageDeleteHook) PreDelete(ctx context.Context, opt *cdp.DeleteOption, opts ...interface{}) error {
	cbs, err := i.l.cubeboxStore.GetCubeboxByImageID(opt.ID)
	if err != nil {
		return fmt.Errorf("failed to get cubebox by image id %s: %w", opt.ID, err)
	}
	if len(cbs) > 0 {
		return fmt.Errorf("cubebox %s is used by %d cubebox", opt.ID, len(cbs))
	}
	return nil

}
