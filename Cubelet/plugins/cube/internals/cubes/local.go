// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubes

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"

	"github.com/tencentcloud/CubeSandbox/Cubelet/api/services/multimetadb/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cdp"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/multimeta"
)

type local struct {
	recovery RecoveryStatus
	config   *cubeboxConfig
	// dbMu guards DB/store replacement during InitHost while background
	// rollback tasks and runtime requests use them.
	dbMu         sync.RWMutex
	db           *utils.CubeStore
	cubeboxStore *cubeboxstore.Store

	client *containerd.Client

	listeners []CubeboxEventListener

	eventChan chan *CubeboxEvent
}

var (
	dbDir                        = "db"
	_     CubeboxAPI             = &local{}
	_     ContainerdClientSetter = &local{}

	registerBucket = multimeta.BucketDefineInternal{
		BucketDefine: &multimetadb.BucketDefine{
			Name:     cubeboxstore.DBBucketSandbox,
			DbName:   "cubebox",
			Describe: "cubebox metadata db",
		},
	}
)

func (l *local) initDb() error {
	basePath := filepath.Join(l.config.RootPath, dbDir)
	if err := os.MkdirAll(path.Clean(basePath), os.ModeDir|0755); err != nil {
		return fmt.Errorf("init dir %s failed %s", basePath, err.Error())
	}
	var err error
	if l.db, err = utils.NewCubeStoreExt(basePath, "meta.db", 10, nil); err != nil {
		return err
	}

	registerBucket.CubeStore = l.db
	multimeta.RegisterBucket(&registerBucket)
	return nil
}

func (l *local) Init(ctx context.Context) error {
	l.dbMu.Lock()
	defer l.dbMu.Unlock()
	if l.db != nil {
		_ = l.db.Close()
		l.db = nil
	}
	l.cubeboxStore = nil
	l.recovery = RecoveryStatus{}
	if err := l.initDb(); err != nil {
		return err
	}
	l.cubeboxStore = cubeboxstore.NewStore(l.db)
	return nil
}

func (l *local) lockStore() (*cubeboxstore.Store, func(), error) {
	l.dbMu.RLock()
	if l.cubeboxStore == nil {
		l.dbMu.RUnlock()
		return nil, nil, fmt.Errorf("cubebox store is not initialized")
	}
	return l.cubeboxStore, l.dbMu.RUnlock, nil
}

func (l *local) lockDB() (*utils.CubeStore, func(), error) {
	l.dbMu.RLock()
	if l.db == nil {
		l.dbMu.RUnlock()
		return nil, nil, fmt.Errorf("cubebox store is not initialized")
	}
	return l.db, l.dbMu.RUnlock, nil
}

type rollbackKV struct{ l *local }

func (k rollbackKV) ReadAll(bucket string) (map[string][]byte, error) {
	db, unlock, err := k.l.lockDB()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return db.ReadAll(bucket)
}

func (k rollbackKV) Set(bucket, key string, value []byte) error {
	db, unlock, err := k.l.lockDB()
	if err != nil {
		return err
	}
	defer unlock()
	return db.Set(bucket, key, value)
}

func (k rollbackKV) Delete(bucket, key string) error {
	db, unlock, err := k.l.lockDB()
	if err != nil {
		return err
	}
	defer unlock()
	return db.Delete(bucket, key)
}

// RollbackStore returns the CubeStore-backed rollback store.
func (l *local) RollbackStore() rollback.Store {
	return rollback.NewBoltStore(rollbackKV{l})
}

func (l *local) Delete(ctx context.Context, opt *DeleteOption) error {
	if opt == nil {
		return nil
	}

	deleteOpt := &cdp.DeleteOption{
		ID:           opt.CubeboxID,
		ResourceType: cdp.ResourceDeleteProtectionTypeCubebox,
	}
	var err error

	if opt.ContainerID == "" {
		err = cdp.PreDelete(ctx, deleteOpt)
	}

	if err == nil && opt.ContainerID != "" {
		_, getErr := l.client.ContainerService().Get(ctx, opt.ContainerID)
		if getErr != nil && !errdefs.IsNotFound(getErr) {
			return fmt.Errorf("cube delete failed to get container %q: %v", opt.ContainerID, getErr)
		} else if getErr == nil {
			return fmt.Errorf("failed to delete container %q: container is still exist", opt.ContainerID)
		}
	}
	if err == nil {
		err = func() error {
			store, unlock, lockErr := l.lockStore()
			if lockErr != nil {
				return lockErr
			}
			defer unlock()
			if opt.ContainerID != "" {
				store.DeleteContainer(opt.ContainerID)
				return store.Sync(opt.CubeboxID)
			}
			return store.DeleteSync(opt.CubeboxID)
		}()
		if err != nil {
			return err
		}
		err = cdp.PostDelete(ctx, deleteOpt)
	}
	if err != nil {
		return fmt.Errorf("failed to delete cubebox %s: %w", opt.CubeboxID, err)
	}
	return nil
}

func getCubebox(store *cubeboxstore.Store, id string) (*cubeboxstore.CubeBox, error) {
	sb, err := store.Get(id)
	if err != nil {
		return nil, err
	}
	if sb.SandboxID == "" {
		sb.SandboxID = sb.ID
	}
	return sb, nil
}

func (l *local) Get(ctx context.Context, id string) (*cubeboxstore.CubeBox, error) {
	store, unlock, err := l.lockStore()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return getCubebox(store, id)
}

func (l *local) Save(ctx context.Context, cb *cubeboxstore.CubeBox, opts ...UpdateCubeboxOpt) error {
	opt := &CubeboxSaveOptions{}
	for _, o := range opts {
		o(opt)
	}
	err := func() error {
		store, unlock, err := l.lockStore()
		if err != nil {
			return err
		}
		defer unlock()
		store.Add(cb)
		return store.Sync(cb.ID)
	}()
	if err != nil {
		return err
	}
	if !opt.NoEvent {
		l.dispatch(&CubeboxEvent{
			EventType: CubeboxEventTypeUpdate,
			Cubebox:   cb,
		})
	}
	return nil
}

func (l *local) SyncByID(ctx context.Context, id string, opts ...UpdateCubeboxOpt) error {
	opt := &CubeboxSaveOptions{}
	for _, o := range opts {
		o(opt)
	}
	var cb *cubeboxstore.CubeBox
	err := func() error {
		store, unlock, err := l.lockStore()
		if err != nil {
			return err
		}
		defer unlock()
		cb, err = getCubebox(store, id)
		if err != nil {
			return err
		}
		return store.Sync(id)
	}()
	if err != nil {
		return err
	}
	if !opt.NoEvent {
		l.dispatch(&CubeboxEvent{
			EventType: CubeboxEventTypeUpdate,
			Cubebox:   cb,
		})
	}
	return nil
}

func (l *local) SetContainerdClient(client *containerd.Client) {
	l.client = client
}

func (l *local) FindContainerOfCubebox(ctx context.Context, id string) (cntr *cubeboxstore.Container, cb *cubeboxstore.CubeBox, err error) {
	store, unlock, lockErr := l.lockStore()
	if lockErr != nil {
		return nil, nil, lockErr
	}
	defer unlock()
	cntr, _ = store.GetContainer(id)

	if cntr != nil && cntr.SandboxID != "" {
		cb, err = store.Get(cntr.SandboxID)
	} else {
		cb, err = store.Get(id)
	}
	if err != nil && !errdefs.IsNotFound(err) {
		return nil, nil, fmt.Errorf("failed to get cubebox from container %s event: %w", id, err)
	}

	if cntr == nil {
		cntr = cb.FirstContainer()
		if cntr == nil {
			return nil, nil, fmt.Errorf("failed to get first container of cubebox %s: %w", id, err)
		}
	}
	return cntr, cb, nil
}

func (l *local) List() []*cubeboxstore.CubeBox {
	store, unlock, err := l.lockStore()
	if err != nil {
		log.G(context.Background()).Errorf("list cubeboxes: %v", err)
		return nil
	}
	defer unlock()
	return store.List()
}

// IsImageInUse reports whether the given image/artifact id is currently
// referenced by any sandbox tracked on this node. It mirrors the protection in
// cubeboxImageDeleteHook and is used by the ext4 artifact destroy path
// (DestroyImage) to refuse removing an OS image that a running sandbox depends
// on, without invoking the runtemplate catalog delete hook.
func (l *local) IsImageInUse(imageID string) (bool, error) {
	store, unlock, err := l.lockStore()
	if err != nil {
		return false, err
	}
	defer unlock()
	cbs, err := store.GetCubeboxByImageID(imageID)
	if err != nil {
		return false, err
	}
	return len(cbs) > 0, nil
}
