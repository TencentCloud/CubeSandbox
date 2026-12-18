// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// cube-volume-juicefs-controller serves the JuiceFS VolumeControllerService
// over gRPC. It runs `juicefs webdav` as a loopback child and translates
// Create/Destroy into WebDAV MKCOL/DELETE, so the control plane needs neither
// FUSE nor privileges.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	vpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/grpc"

	"github.com/tencentcloud/CubeSandbox/examples/volume/juicefs/controller/internal/server"
	"github.com/tencentcloud/CubeSandbox/examples/volume/juicefs/controller/internal/webdav"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetPrefix("[cube-volume-juicefs-controller] ")
	log.SetFlags(log.LstdFlags)
	if err := run(); err != nil {
		log.Fatalf("ERROR: %v", err)
	}
}

func run() error {
	confPath := envOr("CUBE_JUICEFS_CONFIG", "/etc/cube/volume-juicefs/volume-juicefs.conf")
	juicefsBin := envOr("JUICEFS_BIN", "/usr/local/bin/juicefs")
	webdavListen := envOr("WEBDAV_LISTEN", "127.0.0.1:19007")
	grpcListen := envOr("GRPC_LISTEN_ADDR", ":9100")
	cacheDir := envOr("WEBDAV_CACHE_DIR", "/tmp/volume-juicefs-webdav")
	// Unset keeps `juicefs webdav` logging to stderr, which kubectl logs captures.
	logPath := os.Getenv("WEBDAV_LOG")

	if _, err := os.Stat(confPath); err != nil {
		return fmt.Errorf("config %q: %w", confPath, err)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fmt.Errorf("create webdav cache dir: %w", err)
	}

	proc, err := startWebdav(confPath, juicefsBin, cacheDir, logPath, webdavListen)
	if err != nil {
		return err
	}
	defer proc.stop(5 * time.Second)

	webdavURL := "http://" + webdavListen
	if err := waitWebdavReady(webdavURL+"/", proc, 60*time.Second); err != nil {
		return fmt.Errorf("wait for juicefs webdav: %w", err)
	}

	lis, err := net.Listen("tcp", grpcListen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", grpcListen, err)
	}
	defer lis.Close()

	grpcSrv := grpc.NewServer()
	vpb.RegisterVolumeControllerServiceServer(grpcSrv, server.New(webdav.New(webdavURL)))
	serveErr := make(chan error, 1)
	go func() { serveErr <- grpcSrv.Serve(lis) }()

	log.Printf("listening on %s (webdav %s)", grpcListen, webdavListen)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case <-ctx.Done():
		log.Printf("shutting down")
		stopGRPC(grpcSrv)
		proc.stop(5 * time.Second)
		return nil
	case <-proc.done:
		return fmt.Errorf("juicefs webdav exited unexpectedly: %v", proc.exitErr)
	case err := <-serveErr:
		if errors.Is(err, grpc.ErrServerStopped) {
			return nil
		}
		return fmt.Errorf("grpc serve: %w", err)
	}
}

type webdavProc struct {
	cmd     *exec.Cmd
	done    chan struct{}
	exitErr error
}

func (p *webdavProc) stop(timeout time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func startWebdav(confPath, juicefsBin, cacheDir, logPath, listen string) (*webdavProc, error) {
	// Source the plugin conf with the same shell semantics as the plugin
	// script, so quoting and META_PASSWORD handling stay identical.
	const script = `set -a; . "$1"; [ -n "${META_URL:-}" ] || { echo "config: META_URL is empty" >&2; exit 1; }; ` +
		`if [ -n "$4" ]; then exec "$2" webdav --cache-dir "$3" --log "$4" "$META_URL" "$5"; ` +
		`else exec "$2" webdav --cache-dir "$3" "$META_URL" "$5"; fi`
	cmd := exec.Command("/bin/sh", "-c", script, "cube-volume-juicefs",
		confPath, juicefsBin, cacheDir, logPath, listen)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start juicefs webdav: %w", err)
	}
	p := &webdavProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.exitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func waitWebdavReady(url string, proc *webdavProc, timeout time.Duration) error {
	client := &http.Client{Timeout: time.Second}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-proc.done:
			return fmt.Errorf("webdav exited before ready: %v", proc.exitErr)
		case <-deadline.C:
			return fmt.Errorf("timed out after %s", timeout)
		case <-ticker.C:
			resp, err := client.Get(url)
			if err != nil {
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return nil
			}
		}
	}
}

func stopGRPC(s *grpc.Server) {
	var once sync.Once
	done := make(chan struct{})
	go func() {
		once.Do(func() { s.GracefulStop() })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.Stop()
		<-done
	}
}
