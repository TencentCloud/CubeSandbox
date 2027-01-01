// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package redisx

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/mna/redisc"
)

type batchMockState struct {
	mu           sync.Mutex
	hashes       map[string][]interface{}
	errors       map[string]error
	inflight     atomic.Int64
	maxInflight  atomic.Int64
	commandDelay time.Duration
}

func (s *batchMockState) recordInflight() func() {
	cur := s.inflight.Add(1)
	for {
		prev := s.maxInflight.Load()
		if cur <= prev || s.maxInflight.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { s.inflight.Add(-1) }
}

type batchMockConn struct {
	addr   string
	state  *batchMockState
	closed bool
}

func (c *batchMockConn) Close() error { c.closed = true; return nil }
func (c *batchMockConn) Err() error   { return nil }
func (c *batchMockConn) Send(string, ...interface{}) error {
	return errors.New("unexpected Send")
}
func (c *batchMockConn) Flush() error                  { return errors.New("unexpected Flush") }
func (c *batchMockConn) Receive() (interface{}, error) { return nil, errors.New("unexpected Receive") }

func (c *batchMockConn) Do(command string, args ...interface{}) (interface{}, error) {
	switch command {
	case "":
		return nil, nil
	case "CLUSTER":
		return []interface{}{
			[]interface{}{int64(0), int64(8191), []interface{}{[]byte("primary-a"), int64(6379)}},
			[]interface{}{int64(8192), int64(16383), []interface{}{[]byte("primary-b"), int64(6379)}},
		}, nil
	case "HGETALL":
		done := c.state.recordInflight()
		defer done()
		if c.state.commandDelay > 0 {
			time.Sleep(c.state.commandDelay)
		}
		key, _ := redis.String(args[0], nil)
		c.state.mu.Lock()
		err := c.state.errors[key]
		vals := c.state.hashes[key]
		c.state.mu.Unlock()
		if err != nil {
			if re, ok := err.(redis.Error); ok {
				return re, nil
			}
			return nil, err
		}
		if vals == nil {
			return []interface{}{}, nil
		}
		return vals, nil
	default:
		return nil, fmt.Errorf("unexpected command %s", command)
	}
}

func newMockBatchCluster(state *batchMockState) *Cluster {
	raw := &redisc.Cluster{StartupNodes: []string{"primary-a:6379"}}
	raw.CreatePool = func(addr string, _ ...redis.DialOption) (*redis.Pool, error) {
		return &redis.Pool{
			MaxIdle:   16,
			MaxActive: 16,
			Wait:      true,
			Dial: func() (redis.Conn, error) {
				return &batchMockConn{addr: addr, state: state}, nil
			},
		}, nil
	}
	return &Cluster{cluster: raw}
}

func TestClusterBatchHGetAllEmpty(t *testing.T) {
	state := &batchMockState{
		hashes: map[string][]interface{}{},
		errors: map[string]error{},
	}
	c := newMockBatchCluster(state)
	defer c.Close()

	res, err := c.BatchHGetAll(nil)
	if err != nil || res != nil {
		t.Fatalf("BatchHGetAll(nil) = (%v, %v), want (nil, nil)", res, err)
	}
	res, err = c.BatchHGetAll([]string{})
	if err != nil || res != nil {
		t.Fatalf("BatchHGetAll(empty) = (%v, %v), want (nil, nil)", res, err)
	}
}

func TestClusterBatchHGetAllOrderMissingWrongTypeAndBoundedConcurrency(t *testing.T) {
	state := &batchMockState{
		hashes:       make(map[string][]interface{}),
		errors:       make(map[string]error),
		commandDelay: 2 * time.Millisecond,
	}
	keys := make([]string, 32)
	for i := range keys {
		k := fmt.Sprintf("node:%d", i)
		keys[i] = k
		switch {
		case i == 5:
			// missing key
		case i == 11:
			state.errors[k] = redis.Error("WRONGTYPE Operation against a key holding the wrong kind of value")
		default:
			state.hashes[k] = []interface{}{[]byte("ins_id"), []byte(k)}
		}
	}

	c := newMockBatchCluster(state)
	defer c.Close()

	results, err := c.BatchHGetAll(keys)
	if err != nil {
		t.Fatalf("BatchHGetAll returned unexpected top-level error: %v", err)
	}
	if len(results) != len(keys) {
		t.Fatalf("len(results) = %d, want %d", len(results), len(keys))
	}
	for i, k := range keys {
		switch i {
		case 5:
			if results[i].Err != nil || len(results[i].Values) != 0 {
				t.Fatalf("missing key %s = (%v, %v), want empty", k, results[i].Values, results[i].Err)
			}
		case 11:
			var re redis.Error
			if !errors.As(results[i].Err, &re) {
				t.Fatalf("key %s err = %v, want redis.Error", k, results[i].Err)
			}
		default:
			if results[i].Err != nil {
				t.Fatalf("key %s unexpected err: %v", k, results[i].Err)
			}
			m, convErr := redis.StringMap(results[i].Values, nil)
			if convErr != nil || m["ins_id"] != k {
				t.Fatalf("key %s got %v (%v), want ins_id=%s", k, m, convErr, k)
			}
		}
	}
	if maxInflight := state.maxInflight.Load(); maxInflight > defaultBatchConcurrency {
		t.Fatalf("max concurrent HGETALL = %d, exceeds bound %d", maxInflight, defaultBatchConcurrency)
	}
}

func TestClusterBatchHGetAllTransportError(t *testing.T) {
	transportErr := errors.New("connection reset by peer")
	state := &batchMockState{
		hashes: map[string][]interface{}{
			"node:ok": {[]byte("ins_id"), []byte("node:ok")},
		},
		errors: map[string]error{
			"node:bad": transportErr,
		},
	}
	c := newMockBatchCluster(state)
	defer c.Close()

	results, err := c.BatchHGetAll([]string{"node:ok", "node:bad"})
	if !errors.Is(err, transportErr) {
		t.Fatalf("top-level err = %v, want %v", err, transportErr)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	if results[0].Err != nil || len(results[0].Values) == 0 {
		t.Fatalf("healthy key lost on sibling transport error: %+v", results[0])
	}
	if !errors.Is(results[1].Err, transportErr) {
		t.Fatalf("failing key err = %v, want %v", results[1].Err, transportErr)
	}
}
