package cubebox

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"golang.org/x/sys/unix"
)

const pagemapTrainingLock = "/run/cube-source-training-pagemap.lock"

func pagemapTrainingActive(sourceID string) bool {
	if os.Getenv("CUBE_COW_TRAINING_PAGEMAP") == "1" {
		return true
	}
	if sourceID == "" {
		return false
	}
	fd, err := unix.Open(pagemapTrainingLock, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != 0 || info.Mode&(unix.S_IFMT|0777) != unix.S_IFREG|0600 {
		return false
	}
	if !errors.Is(unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB), unix.EWOULDBLOCK) {
		return false
	}
	var source [256]byte
	n, err := unix.Read(fd, source[:])
	return err == nil && n < len(source) && string(source[:n]) == sourceID
}

// The training-only request runs after successful Create work and before the
// handler returns. Failed samples are logged and omitted from training.
func (s *service) sampleCreateTrainingPagemap(ctx context.Context, sandboxID, sourceID string) {
	if sandboxID == "" || !pagemapTrainingActive(sourceID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	start := time.Now()
	box, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err == nil {
		err = s.updateSnapshotShim(ctx, box, map[string]string{
			shimUpdateActionAnnotation: "TrainingPagemap",
		})
	}
	if err != nil {
		log.G(ctx).Warnf("COW_TRAINING_PAGEMAP_FAILED %s %v", sandboxID, err)
		return
	}
	log.G(ctx).Infof("COW_TRAINING_PAGEMAP_RPC %s %d", sandboxID, time.Since(start).Microseconds())
}
