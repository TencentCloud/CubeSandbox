// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// cube-volume-nfs attaches NFS directories through the Volume plugin
// framework, with two entries sharing one driver core:
//
//	binary 协议（CubeMaster/Cubelet fork，每 Hook 一进程）:
//	    cube-volume-nfs --op <create|destroy|attach|detach> [--<key> <value> ...]
//	rpc 协议（长驻 gRPC daemon，经 socket_path 连接）:
//	    cube-volume-nfs serve
//
// All hook semantics live in internal/driver; the rpc entry is a thin adapter
// in internal/grpcsrv.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tencentcloud/CubeSandbox/examples/volume/nfs/internal/driver"
	"github.com/tencentcloud/CubeSandbox/examples/volume/nfs/internal/grpcsrv"
)

type options struct {
	op, id, namespace, baseDir, metadata string
	privateData                          string
	refCount                             int64
}

type result struct {
	HostPath    string            `json:"host_path,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	PrivateData string            `json:"private_data,omitempty"`
	Error       string            `json:"error"`
	ErrorKind   string            `json:"error_kind,omitempty"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		serve()
		return
	}
	cli()
}

// cli runs one binary-protocol hook: flags in, a single JSON line out
// (stdout), diagnostics to stderr.
func cli() {
	var o options
	flag.StringVar(&o.op, "op", "", "create, destroy, attach or detach")
	flag.StringVar(&o.id, "volume-id", "", "CubeSandbox volume ID")
	flag.StringVar(&o.namespace, "namespace", "", "Cubelet namespace")
	flag.StringVar(&o.baseDir, "volume-base-dir", "", "Cubelet volume base directory")
	flag.StringVar(&o.metadata, "metadata", "", "metadata from Attach")
	flag.Int64Var(&o.refCount, "ref-count", 0, "Cubelet local reference count")
	flag.String("name", "", "volume name")
	flag.String("sandbox-id", "", "sandbox ID")
	flag.StringVar(&o.privateData, "private-data", "", "volume binding returned by Create")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := run(ctx, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		res = errorResult(o.op, err)
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(res); encodeErr != nil {
		fmt.Fprintln(os.Stderr, encodeErr)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) (result, error) {
	d := driver.New(driver.Options{})
	switch o.op {
	case "create":
		res, err := d.Create(ctx, driver.CreateParams{VolumeID: o.id})
		if err != nil {
			return result{}, err
		}
		return result{PrivateData: res.PrivateData}, nil
	case "destroy":
		return result{}, d.Destroy(ctx, driver.DestroyParams{VolumeID: o.id, PrivateData: o.privateData})
	case "attach":
		res, err := d.Attach(ctx, driver.AttachParams{
			SandboxID:   "",
			Namespace:   o.namespace,
			VolumeID:    o.id,
			RefCount:    o.refCount,
			BaseDir:     o.baseDir,
			PrivateData: o.privateData,
		})
		if err != nil {
			return result{}, err
		}
		return result{HostPath: res.HostPath, Metadata: res.Metadata}, nil
	case "detach":
		var meta map[string]string
		if err := json.Unmarshal([]byte(o.metadata), &meta); err != nil {
			return result{}, fmt.Errorf("invalid NFS attachment metadata: %w", err)
		}
		return result{}, d.Detach(ctx, driver.DetachParams{
			Namespace: o.namespace,
			VolumeID:  o.id,
			RefCount:  o.refCount,
			Metadata:  meta,
		})
	default:
		return result{}, fmt.Errorf("unknown hook operation %q", o.op)
	}
}

// serve runs the rpc entry until SIGINT/SIGTERM.
func serve() {
	log.SetPrefix("[cube-volume-nfs-rpc] ")
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := grpcsrv.Serve(ctx, driver.New(driver.Options{})); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
