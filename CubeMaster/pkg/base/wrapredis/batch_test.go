// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package wrapredis

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
)

type countingConn struct {
	redis.Conn
	flushes      *atomic.Int64
	failFlushErr error
	stickyErr    error
}

func (c *countingConn) Err() error {
	if c.stickyErr != nil {
		return c.stickyErr
	}
	return c.Conn.Err()
}

func (c *countingConn) Flush() error {
	if c.flushes != nil {
		c.flushes.Add(1)
	}
	if c.failFlushErr != nil {
		c.stickyErr = c.failFlushErr
		return c.failFlushErr
	}
	return c.Conn.Flush()
}

func newMiniredisWrap(t *testing.T, mr *miniredis.Miniredis, maxRetry int, flushes *atomic.Int64) *RedisWrap {
	t.Helper()
	conf := &config.RedisConf{
		Nodes:       mr.Addr(),
		MaxActive:   8,
		MaxIdle:     2,
		MaxRetry:    maxRetry,
		IdleTimeout: 30,
	}
	rw := &RedisWrap{
		ModuleName: "test-batch",
		Addr:       mr.Addr(),
		redisConf:  conf,
		RedisConnPool: &redis.Pool{
			MaxIdle:     conf.MaxIdle,
			MaxActive:   conf.MaxActive,
			IdleTimeout: 30 * time.Second,
			Wait:        true,
			Dial: func() (redis.Conn, error) {
				raw, err := redis.Dial("tcp", mr.Addr())
				if err != nil {
					return nil, err
				}
				return &countingConn{
					Conn:    raw,
					flushes: flushes,
				}, nil
			},
		},
	}
	t.Cleanup(func() { _ = rw.RedisConnPool.Close() })
	return rw
}

func TestBatchHGetAllEmpty(t *testing.T) {
	mr := miniredis.RunT(t)
	var flushes atomic.Int64
	rw := newMiniredisWrap(t, mr, 2, &flushes)

	res, err := rw.BatchHGetAll(nil)
	require.NoError(t, err)
	assert.Nil(t, res)
	assert.Equal(t, int64(0), flushes.Load())
}

func TestBatchHGetAllChunkingAndSingleConn(t *testing.T) {
	mr := miniredis.RunT(t)
	const total = 450 // 3 chunks with DefaultBatchHGetAllSize (200)
	keys := make([]string, total)
	for i := 0; i < total; i++ {
		k := fmt.Sprintf("cube:v1:master:node:metric:node-%04d", i)
		keys[i] = k
		if i%10 != 0 {
			mr.HSet(k, "ins_id", fmt.Sprintf("node-%04d", i), "mvm_num", fmt.Sprintf("%d", i))
		}
	}

	var flushes atomic.Int64
	rw := newMiniredisWrap(t, mr, 2, &flushes)

	results, err := rw.BatchHGetAll(keys)
	require.NoError(t, err)
	require.Len(t, results, total)
	assert.Equal(t, int64(3), flushes.Load(), "450 keys with batchSize=200 should flush 3 times")
	assert.LessOrEqual(t, rw.RedisConnPool.ActiveCount(), 1)

	for i := 0; i < total; i++ {
		require.NoError(t, results[i].Err)
		if i%10 == 0 {
			assert.Empty(t, results[i].Values)
			continue
		}
		m, convErr := redis.StringMap(results[i].Values, nil)
		require.NoError(t, convErr)
		assert.Equal(t, fmt.Sprintf("node-%04d", i), m["ins_id"])
		assert.Equal(t, fmt.Sprintf("%d", i), m["mvm_num"])
	}
}

func TestBatchHGetAllWrongTypeDoesNotRetryOrAbortHealthyKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.HSet("k1", "ins_id", "n1")
	require.NoError(t, mr.Set("k-bad", "plain-string"))
	mr.HSet("k3", "ins_id", "n3")

	var flushes atomic.Int64
	rw := newMiniredisWrap(t, mr, 3, &flushes)

	results, err := rw.BatchHGetAll([]string{"k1", "k-bad", "k3"})
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, int64(1), flushes.Load(), "deterministic WRONGTYPE must not retry")

	require.NoError(t, results[0].Err)
	m0, err := redis.StringMap(results[0].Values, nil)
	require.NoError(t, err)
	assert.Equal(t, "n1", m0["ins_id"])

	var re redis.Error
	assert.True(t, errors.As(results[1].Err, &re), "expected redis.Error for WRONGTYPE, got %v", results[1].Err)

	require.NoError(t, results[2].Err)
	m2, err := redis.StringMap(results[2].Values, nil)
	require.NoError(t, err)
	assert.Equal(t, "n3", m2["ins_id"])
}

func TestBatchHGetAllTransportFailureRetries(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.HSet("k1", "ins_id", "n1")

	var dialCount atomic.Int64
	rw := &RedisWrap{
		ModuleName: "test-retry",
		Addr:       mr.Addr(),
		redisConf: &config.RedisConf{
			Nodes:    mr.Addr(),
			MaxRetry: 2,
		},
		RedisConnPool: &redis.Pool{
			MaxIdle:   2,
			MaxActive: 4,
			Wait:      true,
			Dial: func() (redis.Conn, error) {
				n := dialCount.Add(1)
				raw, err := redis.Dial("tcp", mr.Addr())
				if err != nil {
					return nil, err
				}
				if n == 1 {
					return &countingConn{Conn: raw, failFlushErr: io.EOF}, nil
				}
				return raw, nil
			},
		},
	}
	defer rw.RedisConnPool.Close()

	results, err := rw.BatchHGetAll([]string{"k1"})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, int64(2), dialCount.Load())
	m, err := redis.StringMap(results[0].Values, nil)
	require.NoError(t, err)
	assert.Equal(t, "n1", m["ins_id"])
}

type failNthFlushConn struct {
	redis.Conn
	flushes      *atomic.Int64
	failAtFlush  int64
	failFlushErr error
	stickyErr    error
}

func (c *failNthFlushConn) Err() error {
	if c.stickyErr != nil {
		return c.stickyErr
	}
	return c.Conn.Err()
}

func (c *failNthFlushConn) Flush() error {
	if c.flushes.Add(1) == c.failAtFlush {
		c.stickyErr = c.failFlushErr
		return c.failFlushErr
	}
	return c.Conn.Flush()
}

func TestBatchHGetAllMidBatchFailureMarksTrailingKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	keys := []string{"k0", "k1", "k2", "k3", "k4", "k5"}
	for i, k := range keys {
		mr.HSet(k, "ins_id", fmt.Sprintf("n%d", i))
	}

	var flushes atomic.Int64
	rw := &RedisWrap{
		ModuleName: "test-mid-batch-fail",
		Addr:       mr.Addr(),
		redisConf: &config.RedisConf{
			Nodes:    mr.Addr(),
			MaxRetry: 1,
		},
		RedisConnPool: &redis.Pool{
			MaxIdle:   2,
			MaxActive: 4,
			Wait:      true,
			Dial: func() (redis.Conn, error) {
				raw, err := redis.Dial("tcp", mr.Addr())
				if err != nil {
					return nil, err
				}
				return &failNthFlushConn{
					Conn:         raw,
					flushes:      &flushes,
					failAtFlush:  2,
					failFlushErr: io.EOF,
				}, nil
			},
		},
	}
	defer rw.RedisConnPool.Close()

	results, err := rw.batchHGetAll(keys, 2)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, results, len(keys))
	assert.Equal(t, int64(2), flushes.Load(), "should stop after chunk 2 fails")

	// Chunk 1 ([0:2]) succeeded and retains its values.
	for i := 0; i < 2; i++ {
		require.NoError(t, results[i].Err, "chunk 1 key %d should succeed", i)
		m, convErr := redis.StringMap(results[i].Values, nil)
		require.NoError(t, convErr)
		assert.Equal(t, fmt.Sprintf("n%d", i), m["ins_id"])
	}

	// Chunk 2 ([2:4]) failed and trailing chunk 3 ([4:6]) was never fetched;
	// all entries from index 2 onward must carry the chunk error so callers
	// cannot mistake unfetched keys for missing keys.
	for i := 2; i < len(keys); i++ {
		assert.ErrorIs(t, results[i].Err, io.EOF, "key %d should be marked with chunk failure error", i)
		assert.Nil(t, results[i].Values, "key %d should have nil values", i)
	}
}

type readonlyMockConn struct {
	sent       int
	quitCalled *atomic.Bool
	closed     bool
}

func (c *readonlyMockConn) Close() error { c.closed = true; return nil }
func (c *readonlyMockConn) Err() error {
	if c.closed {
		return errors.New("closed")
	}
	return nil
}
func (c *readonlyMockConn) Do(cmd string, _ ...interface{}) (interface{}, error) {
	if strings.EqualFold(cmd, "QUIT") {
		c.quitCalled.Store(true)
		return "OK", nil
	}
	return nil, nil
}
func (c *readonlyMockConn) Send(string, ...interface{}) error {
	c.sent++
	return nil
}
func (c *readonlyMockConn) Flush() error { return nil }
func (c *readonlyMockConn) Receive() (interface{}, error) {
	return redis.Error("READONLY You can't write against a read only replica."), nil
}

// startFakeSentinel starts a minimal TCP responder for SENTINEL get-master-addr-by-name.
func startFakeSentinel(t *testing.T, masterAddr string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(masterAddr)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				r := bufio.NewReader(nc)
				// Read RESP array header + elements for SENTINEL get-master-addr-by-name <name>
				line, readErr := r.ReadString('\n')
				if readErr != nil {
					return
				}
				if strings.HasPrefix(line, "*") {
					var n int
					_, _ = fmt.Sscanf(line, "*%d", &n)
					for i := 0; i < n*2; i++ {
						if _, readErr = r.ReadString('\n'); readErr != nil {
							return
						}
					}
				}
				resp := fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(host), host, len(port), port)
				_, _ = nc.Write([]byte(resp))
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestBatchHGetAllSentinelReadonlyFailover(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.HSet("k1", "ins_id", "n1")
	mr.HSet("k2", "ins_id", "n2")

	sentinelAddr := startFakeSentinel(t, mr.Addr())
	var quitCalled atomic.Bool

	rw := &RedisWrap{
		ModuleName: "test-sentinel-readonly",
		redisConf: &config.RedisConf{
			MasterName:    "mymaster",
			SentinelNodes: sentinelAddr,
			MaxRetry:      2,
		},
		RedisConnPool: &redis.Pool{
			MaxIdle:   2,
			MaxActive: 4,
			Wait:      true,
			Dial: func() (redis.Conn, error) {
				return &readonlyMockConn{quitCalled: &quitCalled}, nil
			},
		},
	}
	defer rw.RedisConnPool.Close()

	results, err := rw.BatchHGetAll([]string{"k1", "k2"})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.True(t, quitCalled.Load(), "demoted replica connection should be poisoned with QUIT")

	m0, err := redis.StringMap(results[0].Values, nil)
	require.NoError(t, err)
	assert.Equal(t, "n1", m0["ins_id"])

	m1, err := redis.StringMap(results[1].Values, nil)
	require.NoError(t, err)
	assert.Equal(t, "n2", m1["ins_id"])
}
