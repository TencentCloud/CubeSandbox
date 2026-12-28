// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package telnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/tatsushid/go-fastping"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const (
	maxRespBodyLength = 8 * 1 << 10
)

var (
	defaultDialTimeOut = 100 * time.Millisecond
	defaultMaxTTL      = 5 * time.Millisecond
	// Probes must not leave an idle connection open to the guest: its TCP
	// keepalive counts as inbound activity and delays idle auto-pause. They
	// also carry SO_MARK so CubeNet can exclude internal probe traffic from
	// idle-activity accounting.
	transport = NewProbeTransport()
)

type ProbeConfig struct {
	Addr string

	Port int32

	InitialDelay time.Duration

	Timeout time.Duration

	Period time.Duration

	SuccessThreshold int32

	FailureThreshold int32

	ProbeTimeout time.Duration

	Action  int
	PingUDP bool

	HttpGetRequest *http.Request
	InstanceType   string

	lastErr atomic.Pointer[error]
}

// Target returns a short human-readable description of the probe target
// (protocol, host, port, and HTTP path when applicable).
func (p *ProbeConfig) Target() string {
	if p == nil {
		return ""
	}
	switch p.Action {
	case ActionTCPSocket:
		return fmt.Sprintf("tcp %s:%d", p.Addr, p.Port)
	case ActionHTTPGet:
		if p.HttpGetRequest != nil && p.HttpGetRequest.URL != nil {
			return fmt.Sprintf("http %s", p.HttpGetRequest.URL.String())
		}
		return fmt.Sprintf("http %s:%d", p.Addr, p.Port)
	case ActionPing:
		if p.PingUDP {
			return fmt.Sprintf("ping(udp) %s", p.Addr)
		}
		return fmt.Sprintf("ping %s", p.Addr)
	default:
		return p.Addr
	}
}

// LastError returns the most recent failed probe attempt error, if any.
func (p *ProbeConfig) LastError() error {
	if p == nil {
		return nil
	}
	if ep := p.lastErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

const (
	ActionTCPSocket = iota
	ActionPing
	ActionHTTPGet
)

func probe(ctx context.Context, p *ProbeConfig, retCh chan error) {
	defer utils.Recover()

	if p.InitialDelay != 0 {
		select {
		case <-time.After(p.InitialDelay):
		case <-ctx.Done():
			return
		}
	}

	select {
	case <-ctx.Done():
		return
	default:
	}

	succCnt := int32(0)
	failureCnt := int32(0)
	innerCtx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	var err error
	end := false
	for {
		select {
		case <-innerCtx.Done():
			err = deadlineError(p, innerCtx.Err(), err)
			goto exitDetect
		case <-ctx.Done():
			return
		default:

			switch p.Action {
			case ActionPing:
				err = doPing(innerCtx, p.Addr, p.Period, p.PingUDP)
			case ActionTCPSocket:
				err = doTCPDetect(fmt.Sprintf("%s:%d", p.Addr, p.Port), p.ProbeTimeout)
			case ActionHTTPGet:
				err, end = doHTTPGet(p.HttpGetRequest, p.ProbeTimeout, p.InstanceType)
			default:
				retCh <- ret.Errorf(errorcode.ErrorCode_InvalidParamFormat, "unknown probe action: %v", p.Action)
				return
			}
			if err != nil {
				e := err
				p.lastErr.Store(&e)
			} else {
				p.lastErr.Store(nil)
			}
			log.G(ctx).Tracef("probe result %v", err)

			if end {
				retCh <- wrapProbeError(p, err, errorcode.ErrorCode_PortBindingFailed)
				return
			}

			if err == nil {
				succCnt += 1

				failureCnt = 0
			} else {
				succCnt = 0
				failureCnt += 1
			}
			if succCnt >= p.SuccessThreshold {
				retCh <- nil
				return
			}

			if failureCnt >= p.FailureThreshold {
				retCh <- wrapProbeError(p, err, errorcode.ErrorCode_PortBindingFailed)
				return
			}
		}
		time.Sleep(p.Period)
	}
exitDetect:
	if succCnt >= p.SuccessThreshold {
		retCh <- nil
		return
	}

	if failureCnt >= p.FailureThreshold || innerCtx.Err() != nil {
		retCh <- wrapProbeError(p, err, errorcode.ErrorCode_PortBindingFailed)
		return
	}
}

// deadlineError keeps the probe target and last attempt's error when the probe
// runs out of time. With the template defaults (300 attempts, 100ms apart, 30s
// budget) the deadline usually expires just before the failure threshold, so
// returning the bare context error hid which port was probed and whether it
// refused, timed out or answered badly.
func deadlineError(p *ProbeConfig, ctxErr, last error) error {
	code := errorcode.ErrorCode_PortBindingFailed
	msg := ctxErr.Error()
	if last != nil {
		if s, ok := ret.FromError(last); ok {
			code = s.Code()
		}
		msg = fmt.Sprintf("%v, last attempt: %v", ctxErr, last)
	}
	if target := p.Target(); target != "" {
		reason := "timed out"
		if errors.Is(ctxErr, context.Canceled) {
			reason = "canceled"
		}
		return ret.Errorf(code, "probe %s %s: %s", target, reason, msg)
	}
	if last == nil {
		return ctxErr
	}
	return ret.Errorf(code, "%s", msg)
}

func wrapProbeError(p *ProbeConfig, err error, code errorcode.ErrorCode) error {
	if err == nil {
		return nil
	}
	target := p.Target()
	if s, ok := ret.FromError(err); ok {
		if target == "" || strings.Contains(s.Message(), target) {
			return err
		}
		return ret.Errorf(s.Code(), "probe %s failed: %s", target, s.Message())
	}
	if target != "" {
		return ret.Errorf(code, "probe %s failed: %s", target, err.Error())
	}
	return ret.Errorf(code, "%s", err.Error())
}

func Telnet(ctx context.Context, p *ProbeConfig) chan error {
	retCh := make(chan error, 1)
	if p.ProbeTimeout == 0 {
		p.ProbeTimeout = defaultDialTimeOut
	}
	go probe(ctx, p, retCh)
	return retCh
}

// DoTCPDetect dials address once as an internal Cubelet probe (marked with
// SO_MARK on Linux so it does not refresh sandbox idle activity).
func DoTCPDetect(address string, dialTimeout time.Duration) error {
	return doTCPDetect(address, dialTimeout)
}

func doTCPDetect(address string, dialTimeout time.Duration) error {
	conn, err := NewProbeDialer(dialTimeout).Dial("tcp", address)
	if err != nil {
		return logError(err)
	}

	defer func() {
		_ = conn.Close()
	}()
	return nil
}

func logError(err error) error {
	netErr, ok := err.(net.Error)
	if !ok {
		return nil
	}

	opErr, ok := netErr.(*net.OpError)
	if !ok {
		return nil
	}

	return fmt.Errorf("network connectivity probe failed: %+v, timeout: %+v", opErr, netErr.Timeout())
}

// DoPing sends one ICMP (or UDP) echo to address.
func DoPing(ctx context.Context, address string, dialTimeout time.Duration, udp bool) error {
	return doPing(ctx, address, dialTimeout, udp)
}

func doPing(ctx context.Context, address string, dialTimeout time.Duration, udp bool) error {
	p := fastping.NewPinger()
	if udp {
		_, _ = p.Network("udp")
	}
	p.MaxRTT = defaultMaxTTL
	err := p.AddIP(address)
	if err != nil {
		return err
	}
	onRecv, timeout := make(chan struct{}), make(chan bool)
	p.OnRecv = func(addr *net.IPAddr, t time.Duration) {
		select {
		case onRecv <- struct{}{}:
		default:
		}
	}
	p.OnIdle = func() {
		select {
		case timeout <- true:
		default:
		}
	}
	go func() {
		defer p.Stop()
		err = p.Run()
		if err != nil {
			select {
			case timeout <- true:
			default:
			}
		}
	}()
	innerCtx, cancel := context.WithTimeout(ctx, defaultMaxTTL)
	defer cancel()
	select {
	case <-onRecv:
		return nil
	case <-timeout:
		return fmt.Errorf("ping timeout")
	case <-ctx.Done():
		return ctx.Err()
	case <-innerCtx.Done():
		return innerCtx.Err()
	}
}

type httpProbeRet struct {
	ErrorCode int    `json:"errcode"`
	ErrorMsg  string `json:"errmsg"`
}

func doHTTPGet(req *http.Request, timeout time.Duration, instanceType string) (err error, end bool) {
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
	res, err := client.Do(req)
	if err != nil {
		return err, false
	}
	defer res.Body.Close()

	if res.StatusCode >= http.StatusOK && res.StatusCode < http.StatusBadRequest {
		return nil, false
	}

	if instanceType == "cubebox" {
		_, _ = io.Copy(io.Discard, res.Body)
		return fmt.Errorf("statuscode:%d", res.StatusCode), false
	}

	b, err := utils.ReadAtMost(res.Body, maxRespBodyLength)
	if err != nil {
		return fmt.Errorf("failed to read body: %w", err), false
	}

	pRes := &httpProbeRet{}
	err = jsoniter.Unmarshal(b, pRes)
	if err != nil {
		pRes.ErrorCode = int(errorcode.ErrorCode_PortBindingFailed)
		pRes.ErrorMsg = string(b)
	}

	if res.StatusCode >= http.StatusInternalServerError {
		return ret.Errorf(errorcode.ErrorCode(pRes.ErrorCode), "%s", pRes.ErrorMsg), true
	}

	return ret.Errorf(errorcode.ErrorCode(pRes.ErrorCode), "%s", pRes.ErrorMsg), false
}
