package prefilter

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func init() {
	mydir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	if os.Getenv("CUBE_MASTER_CONFIG_PATH") == "" {
		os.Setenv("CUBE_MASTER_CONFIG_PATH", filepath.Clean(filepath.Join(mydir, "../../../conf.yaml")))
	}
	if _, err := config.Init(); err != nil {
		panic(err)
	}
}

func TestPreFilterExcludesUnhealthyNode(t *testing.T) {
	now := time.Now()
	fresh := &node.Node{
		InsID: "node-fresh", IP: "10.0.0.1", Healthy: true,
		MetaDataUpdateAt: now, MetricUpdate: now, MetricLocalUpdateAt: now,
	}
	stale := &node.Node{
		InsID: "node-stale", IP: "10.0.0.2", Healthy: false, UnhealthyReason: "HeartbeatExpired",
		MetaDataUpdateAt: now, MetricUpdate: now, MetricLocalUpdateAt: now,
	}

	original := getSchedulableNodesByInstanceType
	getSchedulableNodesByInstanceType = func(n int, product string) node.NodeList {
		return node.NodeList{fresh, stale}
	}
	t.Cleanup(func() { getSchedulableNodesByInstanceType = original })

	got, err := NewPreFilter().Select(&selctx.SelectorCtx{Ctx: context.Background(), InstanceType: "valid"})
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 || got[0].ID() != fresh.ID() {
		t.Fatalf("got %+v", got)
	}
}

func TestPreFilterExcludesMetricTimeoutNode(t *testing.T) {
	now := time.Now()
	timeout := config.GetConfig().Scheduler.MetricUpdateTimeout
	fresh := &node.Node{
		InsID: "node-fresh", IP: "10.0.0.1", Healthy: true,
		MetaDataUpdateAt: now, MetricUpdate: now, MetricLocalUpdateAt: now,
	}
	staleMetric := &node.Node{
		InsID: "node-stale-metric", IP: "10.0.0.2", Healthy: true,
		MetaDataUpdateAt:    now,
		MetricUpdate:        now.Add(-(timeout + time.Second)),
		MetricLocalUpdateAt: now.Add(-(timeout + time.Second)),
	}

	original := getSchedulableNodesByInstanceType
	getSchedulableNodesByInstanceType = func(n int, product string) node.NodeList {
		future := &node.Node{
			InsID: "node-future", IP: "10.0.0.3", Healthy: true,
			MetaDataUpdateAt: now, MetricUpdate: now.Add(time.Hour), MetricLocalUpdateAt: now,
		}
		return node.NodeList{fresh, staleMetric, future}
	}
	t.Cleanup(func() { getSchedulableNodesByInstanceType = original })

	got, err := NewPreFilter().Select(&selctx.SelectorCtx{Ctx: context.Background(), InstanceType: "valid"})
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if got.Len() != 1 || got[0].ID() != fresh.ID() {
		t.Fatalf("got %+v", got)
	}
}
