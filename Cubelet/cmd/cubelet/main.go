// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

/*
	Copyright (c) 2022 Tencent
	All rights reserved
	Date: 2022-09-22
*/

package main

import (
	gocontext "context"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	containerdlog "github.com/containerd/log"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/containerd/v2/pkg/sys"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/moby/sys/mountinfo"
	"github.com/sirupsen/logrus"
	dynamConf "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	_ "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/nsenter"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/version"
	"github.com/tencentcloud/CubeSandbox/Cubelet/services/server"
	srvconfig "github.com/tencentcloud/CubeSandbox/Cubelet/services/server/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"github.com/urfave/cli/v2"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/net/context"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/grpclog"
)

const (
	CubeShimTopdir          = "/run/cube-containers/shared"
	CubeShimSandboxes       = "/run/cube-containers/shared/sandboxes"
	CubeMntNsDirPath        = "/usr/local/services/cubetoolbox/cubeletmnt"
	CubeMntNsFilePath       = "/usr/local/services/cubetoolbox/cubeletmnt/mnt"
	CubeMainProcMutexLock   = "/run/cubelock.db"
	CubeDeployedInBigPodEnv = "CUBELET_DEPLOYED_IN_BIG_POD"
)

type startupMode int

const (
	startupModeSpawnPrivateMnt startupMode = iota
	startupModeReexecChild
	startupModeDirect
)

func main() {
	if len(os.Args) > 1 {
		if os.Args[1] == "--version" || os.Args[1] == "-v" || os.Args[1] == "--help" || os.Args[1] == "-h" {
			app := App()
			app.Action = nil
			if err := app.Run(os.Args); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "Cubelet: %s\n", err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}

	os.Setenv("CONTAINERD_SUPPRESS_DEPRECATION_WARNINGS", "true")
	mntPath := os.Getenv("NEED_SET_MNT")
	inBigPod, err := deployedInBigPod()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Cubelet: %v\n", err)
		os.Exit(1)
	}

	switch resolveStartupMode(mntPath, inBigPod) {
	case startupModeSpawnPrivateMnt:
		runtime.LockOSThread()
		if needNewMnt(CubeMntNsFilePath) {
			if err := newCubeMnt(); err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "newCubeMnt fail,%v\n", err)
				time.Sleep(time.Second)
				os.Exit(1)
			}
		}

		if err := startSelf(os.Args[1:], []string{fmt.Sprintf("NEED_SET_MNT=%s", CubeMntNsFilePath)}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "startSelf fail,%v\n", err)
			time.Sleep(time.Second)
			os.Exit(1)
		}
	case startupModeReexecChild:
		parentExit()
		runApp()
	case startupModeDirect:
		if err := os.MkdirAll(CubeShimSandboxes, 0755); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "mkdir %s fail,%v\n", CubeShimSandboxes, err)
			os.Exit(1)
		}
		runApp()
	}
}

func deployedInBigPod() (bool, error) {
	raw := strings.TrimSpace(os.Getenv(CubeDeployedInBigPodEnv))
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s=%q: %w", CubeDeployedInBigPodEnv, raw, err)
	}
	return v, nil
}

func resolveStartupMode(mntPath string, inBigPod bool) startupMode {
	if mntPath != "" {
		return startupModeReexecChild
	}
	if inBigPod {
		return startupModeDirect
	}
	return startupModeSpawnPrivateMnt
}

func runApp() {
	app := App()
	if err := app.Run(os.Args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Cubelet: %s\n", err)
		os.Exit(1)
	}
}

func needNewMnt(path string) bool {

	exist, _ := utils.DenExist(path)
	if !exist {
		return true
	}

	exist, _ = mountinfo.Mounted(path)

	return !exist
}

func parentExit() {
	ppid, pid := os.Getppid(), os.Getpid()
	if pp, err := os.FindProcess(ppid); err == nil {
		if err = pp.Kill(); err != nil {
			stdlog.Printf("%d kill parent:%d,err:%v", pid, ppid, err)
		}
	}
}

func startSelf(args []string, env []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

func newCubeMnt() error {

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	newMntPID := 0
	var newMntErr error
	startDone := make(chan int, 1)

	go func(ctx context.Context) {
		defer cancel()
		cmd := exec.CommandContext(ctx, "sleep", "60")
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		// Use Cloneflags only (not Unshareflags) so that Go does not run
		// its automatic post-unshare mount("none", "/", MS_REC|MS_PRIVATE)
		// (see runtime.forkAndExecInChild1 in the Go stdlib). CLONE_NEWNS
		// in Cloneflags still gives us a fresh mount namespace, and the
		// kernel preserves the shared-propagation peer group relationship
		// for mounts copied from the parent. That is a prerequisite for
		// the subsequent `mount --make-rslave /` to slave this ns's root
		// back to the host's shared group.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		}
		if err := cmd.Start(); err != nil {
			newMntErr = fmt.Errorf("start newCubeMnt job error: %v", err)
			return
		}
		newMntPID = cmd.Process.Pid
		startDone <- 1
		if err := cmd.Wait(); err != nil {
			newMntErr = fmt.Errorf("wait newCubeMnt job error: %v", err)
			return
		}

	}(ctx)
	<-startDone
	if newMntPID == 0 || newMntErr != nil {
		return fmt.Errorf("new mnt job fail:%v", newMntErr)
	}

	_ = unix.Unmount(CubeShimTopdir, 0)
	_ = unix.Unmount(CubeMntNsDirPath, 0)
	_ = unix.Unmount(CubeMntNsFilePath, 0)

	cmds := [][]string{
		{"mkdir", "-p", CubeShimTopdir},
		{"mkdir", "-p", CubeShimSandboxes},
		// Re-slave the root of cubelet's new mount namespace so that mount
		// events happening in the host (init) namespace — e.g. operators
		// mounting a new network storage volume after cubelet has started —
		// propagate into this ns and become visible to prepareHostDirVolume.
		// Without this, a freshly-added host mount is invisible here and
		// any sandbox requesting a hostPath under it fails with ENOENT.
		// Propagation is one-way (slave): mounts performed inside this ns
		// (shim bind-mounts etc.) do not flow back to the host ns.
		// Prerequisite: the host's "/" must be shared (true on systemd-based
		// distros by default; our compute nodes confirm shared:1).
		{"nsenter", "-t", fmt.Sprintf("%d", newMntPID), "-m", "mount", "--make-rslave", "/"},
		{"nsenter", "-t", fmt.Sprintf("%d", newMntPID), "-m", "mount", "--bind", "--make-shared", CubeShimTopdir, CubeShimTopdir},
		{"mkdir", "-p", CubeMntNsDirPath},
		{"touch", CubeMntNsFilePath},
		{"mount", "--bind", "--make-private", CubeMntNsDirPath, CubeMntNsDirPath},
		{"mount", "--bind", fmt.Sprintf("/proc/%d/ns/mnt", newMntPID), CubeMntNsFilePath},
		{"kill", "-9", fmt.Sprintf("%d", newMntPID)},
	}

	for _, cmd := range cmds {
		if _, stderr, err := utils.ExecV(cmd, utils.DefaultTimeout); err != nil {
			return fmt.Errorf("stable mnt mountpoint err:%v,%v:%v", cmd, stderr, err)
		}
	}
	return nil
}

const usage = `cubelet --help`

func init() {

	grpclog.SetLoggerV2(grpclog.NewLoggerV2(io.Discard, io.Discard, io.Discard))

	cli.VersionPrinter = func(c *cli.Context) {
		fmt.Println(version.VersionString("cubelet"))
	}
}

func App() *cli.App {
	var managementDir managementauth.DirectoryFlag
	app := cli.NewApp()
	app.Name = "cubelet"
	app.Version = version.Version
	app.Usage = usage
	app.Description = `cubelet xxxx`
	app.Flags = []cli.Flag{
		&cli.GenericFlag{
			Name:  managementauth.DirectoryOption,
			Value: &managementDir,
			Usage: "require Master mTLS on TCP gRPC using bundle.json in this directory",
		},
		&cli.StringFlag{
			Name:    "config",
			Aliases: []string{"c"},
			Usage:   "path to the configuration file",
			Value:   filepath.Join(defaults.DefaultConfigDir, "config.toml"),
		},
		&cli.StringFlag{
			Name:    "log-level",
			Aliases: []string{"l"},
			Value:   "warn",
			Usage:   "set the logging level [trace, debug, info, warn, error, fatal, panic]",
		},
		&cli.StringFlag{
			Name:    "address",
			Aliases: []string{"a"},
			Usage:   "address for cubelet's GRPC server",
		},
		&cli.StringFlag{
			Name:  "root",
			Usage: "cubelet root directory",
		},
		&cli.StringFlag{
			Name:  "state",
			Usage: "cubelet state directory",
		},
		&cli.StringFlag{
			Name:  "logpath",
			Value: srvconfig.DefaultCubeLogPath,
			Usage: "cubelog log directory",
		},
		&cli.IntFlag{
			Name:  "log-roll-num",
			Value: srvconfig.DefaultCubeLogFileNum,
			Usage: "cubelog files roll number",
		},
		&cli.StringFlag{
			Name:  "log-roll-size",
			Value: string(srvconfig.DefaultCubeLogFileSize),
			Usage: "cubelog files roll size (500m, 1g; unitless integer is MiB)",
		},
		&cli.IntFlag{
			Name:  "state-tmpfs-size",
			Value: 1024,
			Usage: "deprecated: the state directory is no longer mounted as tmpfs",
		},
		&cli.IntFlag{
			Name:  "go-max-procs",
			Value: 32,
		},
		&cli.IntFlag{
			Name:  "go-gc-percent",
			Value: 500,
		},
		&cli.StringFlag{
			Name:  "dynamic-conf-path",
			Value: "/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml",
			Usage: "dynamic config path for cubelet",
		},
		&cli.BoolFlag{
			Name:  "no-dynamic-path",
			Usage: "start with no dynamic path",
		},
	}
	app.Action = func(context *cli.Context) error {
		var (
			start         = time.Now()
			signals       = make(chan os.Signal, 2048)
			serverC       = make(chan *server.Server, 1)
			ctx, cancel   = gocontext.WithCancel(gocontext.Background())
			config        = platformAgnosticDefaultConfig()
			mainMutexLock *utils.CubeStore
		)

		runtime.GOMAXPROCS(context.Int("go-max-procs"))
		debug.SetGCPercent(context.Int("go-gc-percent"))

		defer cancel()

		configPath := context.String("config")
		_, err := os.Stat(configPath)
		if !os.IsNotExist(err) || context.IsSet("config") {
			if err := srvconfig.LoadConfig(ctx, configPath, config); err != nil {
				return err
			}
		}

		if err := applyFlags(context, config); err != nil {
			return err
		}
		managementStore, err := managementDir.Open(managementauth.Node, context.Args().Slice())
		if err != nil {
			return fmt.Errorf("load management TLS credentials: %w", err)
		}
		if managementStore != nil && strings.TrimSpace(config.GRPC.TCPAddress) == "" {
			return fmt.Errorf("management TLS requires a TCP gRPC address")
		}
		if err := config.CubeLog.ApplyDefaults(); err != nil {
			return err
		}
		ensureRequiredPlugins(config)

		_, err = dynamConf.Init(config.DynamicConfigPath, context.Bool("no-dynamic-path"))
		if err != nil {
			return err
		}

		initCubeLog("Cubelet", config.CubeLog)
		if managementStore != nil {
			report := func(err error) {
				if err != nil {
					CubeLog.WithContext(ctx).Errorf("management TLS reload failed: %v", err)
				} else if current, err := managementStore.Current(); err == nil {
					CubeLog.WithContext(ctx).Infof("management TLS revision %d active", current.Revision())
				}
			}
			report(nil)
			go managementStore.Watch(ctx, report)
		} else if config.GRPC.TCPAddress != "" {
			CubeLog.WithContext(ctx).Infof("management TCP transport: legacy plaintext")
		}

		if err := server.CreateTopLevelDirectories(config); err != nil {
			return err
		}

		done := handleSignals(ctx, signals, serverC, cancel)

		signal.Notify(signals, handledSignals...)

		mainMutexLock, err = utils.NewCubeStore(CubeMainProcMutexLock, &bolt.Options{
			Timeout: time.Second,
		})
		if err != nil {
			CubeLog.WithContext(ctx).Fatalf("mainMutexLock fail")
			return fmt.Errorf("mainMutexLock: %w", err)
		}
		defer mainMutexLock.Close()

		err = setPidFile(config.PidFile)
		if err != nil {
			log.G(ctx).WithError(err).Warn("set pid file failed")
		}

		if err := prepareStateDir(config.State, context.IsSet("state-tmpfs-size")); err != nil {
			return fmt.Errorf("prepareStateDir: %w", err)
		}

		if err := ensureRootSharedMount(config.Root); err != nil {
			log.G(ctx).WithError(err).Warn("ensure root shared mount failed")
		}

		if err := mount.SetTempMountLocation(filepath.Join(config.Root, "tmpmounts")); err != nil {
			return fmt.Errorf("creating temp mount location: %w", err)
		}

		warnings, err := mount.CleanupTempMounts(0)
		if err != nil {
			log.G(ctx).WithError(err).Error("unmounting temp mounts")
		}
		for _, w := range warnings {
			log.G(ctx).WithError(w).Warn("cleanup temp mount")
		}

		cubeTapPath := os.Getenv("CUBE_TAP_SERV_PATH")
		if cubeTapPath != "" {
			config.CubeTap.Address = cubeTapPath
		}
		log.G(ctx).Debugf("cubeTap path is %s", config.CubeTap.Address)

		if config.GRPC.Address == "" {
			return fmt.Errorf("grpc address cannot be empty: %w", errdefs.ErrInvalidArgument)
		}
		if config.TTRPC.Address == "" {

			config.TTRPC.Address = fmt.Sprintf("%s.ttrpc", config.GRPC.Address)
			config.TTRPC.UID = config.GRPC.UID
			config.TTRPC.GID = config.GRPC.GID
		}
		log.G(ctx).WithFields(logrus.Fields{
			"version":  version.Version,
			"revision": version.Revision,
		}).Info("starting cubelet")

		type srvResp struct {
			s   *server.Server
			err error
		}

		chsrv := make(chan srvResp)
		go func() {
			defer close(chsrv)

			serverTmp, err := server.NewWithManagementTLS(ctx, config, managementStore)
			if err != nil {
				select {
				case chsrv <- srvResp{err: err}:
				case <-ctx.Done():
				}
				return
			}

			select {
			case <-ctx.Done():
				serverTmp.Stop()
			case chsrv <- srvResp{s: serverTmp}:
			}
		}()

		var serverTmp *server.Server
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-chsrv:
			if r.err != nil {
				return r.err
			}
			serverTmp = r.s
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case serverC <- serverTmp:
		}

		if config.Debug.Address != "" {
			var l net.Listener
			if isLocalAddress(config.Debug.Address) {
				if l, err = sys.GetLocalListener(config.Debug.Address, config.Debug.UID, config.Debug.GID); err != nil {
					return fmt.Errorf("failed to get listener for debug endpoint: %w", err)
				}
			} else {
				if l, err = net.Listen("tcp", config.Debug.Address); err != nil {
					return fmt.Errorf("failed to get listener for debug endpoint: %w", err)
				}
			}
			serve(ctx, l, serverTmp.ServeDebug)
		}

		if config.HttpConfig.Address != "" {
			l, err := net.Listen("tcp", config.HttpConfig.Address)
			if err != nil {
				return fmt.Errorf("failed to get listener for Http endpoint: %w", err)
			}
			serve(ctx, l, serverTmp.ServeHttp)
		}

		tl, err := sys.GetLocalListener(config.TTRPC.Address, config.TTRPC.UID, config.TTRPC.GID)
		if err != nil {
			return fmt.Errorf("failed to get listener for main ttrpc endpoint: %w", err)
		}
		serve(ctx, tl, serverTmp.ServeTTRPC)

		if config.GRPC.TCPAddress != "" {
			l, err := net.Listen("tcp", config.GRPC.TCPAddress)
			if err != nil {
				return fmt.Errorf("failed to get listener for TCP grpc endpoint: %w", err)
			}
			serve(ctx, l, serverTmp.ServeTCP)
		}

		l, err := sys.GetLocalListener(config.GRPC.Address, config.GRPC.UID, config.GRPC.GID)
		if err != nil {
			return fmt.Errorf("failed to get listener for main endpoint: %w", err)
		}
		serve(ctx, l, serverTmp.ServeGRPC)

		if config.OperationServer.Address != "" && !config.OperationServer.Disable {
			ol, err := sys.GetLocalListener(config.OperationServer.Address, config.OperationServer.UID, config.OperationServer.GID)
			if err != nil {
				return fmt.Errorf("failed to get listener for operation sockPath: %w", err)
			}
			serve(ctx, ol, serverTmp.ServeOperation)
		}

		ul, err := sys.GetLocalListener(config.CubeTap.Address, config.CubeTap.UID, config.CubeTap.GID)
		if err != nil {
			return fmt.Errorf("failed to get listener for cubetap sockPath: %w", err)
		}
		serve(ctx, ul, serverTmp.ServeTap)

		if managementStore != nil {
			if _, err := managementStore.Current(); err != nil {
				return fmt.Errorf("management TLS unavailable at startup: %w", err)
			}
		}
		if err := notifyReady(ctx); err != nil {
			log.G(ctx).WithError(err).Warn("notify ready failed")
		}
		log.G(ctx).Infof("cubelet successfully booted in %fs", time.Since(start).Seconds())
		CubeLog.WithContext(ctx).Errorf("cubelet successfully booted in %fs", time.Since(start).Seconds())

		logLevel := dynamConf.GetCommon().LogLevel
		if logLevel == "" {
			logLevel = context.String("log-level")
		}
		CubeLog.SetLevel(CubeLog.StringToLevel(strings.ToUpper(logLevel)))
		containerdlog.SetLevel(strings.ToLower(logLevel))
		<-done
		return nil
	}
	return app
}

func ensureRequiredPlugins(config *srvconfig.Config) {
	if config == nil || config.Config == nil {
		return
	}
	required := map[string]struct{}{}
	for _, id := range config.RequiredPlugins {
		required[id] = struct{}{}
	}
	for _, id := range criticalCubeletPluginURIs() {
		if _, ok := required[id]; ok {
			continue
		}
		config.RequiredPlugins = append(config.RequiredPlugins, id)
		required[id] = struct{}{}
	}
}

func criticalCubeletPluginURIs() []string {
	return []string{
		string(constants.InternalPlugin) + "." + constants.StorageID.ID(),
		string(constants.InternalPlugin) + "." + constants.CubeboxID.ID(),
		string(constants.WorkflowPlugin) + "." + constants.WorkflowID.ID(),
		string(constants.CubeboxServicePlugin) + "." + constants.CubeboxServiceID.ID(),
	}
}

func serve(ctx gocontext.Context, l net.Listener, serveFunc func(net.Listener) error) {
	path := l.Addr().String()
	log.G(ctx).WithField("address", path).Info("serving...")
	go func() {
		defer func() { _ = l.Close() }()
		if err := serveFunc(l); err != nil {
			log.G(ctx).WithError(err).WithField("address", path).Fatal("serve failure")
		}
	}()
}

func applyFlags(context *cli.Context, config *srvconfig.Config) error {

	if err := setLogLevel(context, config); err != nil {
		return err
	}

	for _, v := range []struct {
		name string
		d    *string
	}{
		{
			name: "root",
			d:    &config.Root,
		},
		{
			name: "state",
			d:    &config.State,
		},
		{
			name: "address",
			d:    &config.GRPC.Address,
		},
		{
			name: "dynamic-conf-path",
			d:    &config.DynamicConfigPath,
		},
	} {
		if s := context.String(v.name); s != "" {
			*v.d = s
		}
	}

	if context.IsSet("logpath") {
		config.CubeLog.Path = context.String("logpath")
	}
	if context.IsSet("log-roll-num") {
		config.CubeLog.FileNum = context.Int("log-roll-num")
	}
	if context.IsSet("log-roll-size") {
		config.CubeLog.FileSize = srvconfig.CubeLogFileSize(context.String("log-roll-size"))
	}
	return nil
}

func setLogLevel(context *cli.Context, config *srvconfig.Config) error {
	l := context.String("log-level")
	if l == "" {
		l = config.Debug.Level
	}
	if l != "" {
		lvl, err := logrus.ParseLevel(l)
		if err != nil {
			return err
		}
		logrus.SetLevel(lvl)
	}
	return nil
}

func setPidFile(pidFile string) error {
	if pidFile == "" {
		return nil
	}
	pid := os.Getpid()
	data := strconv.FormatInt(int64(pid), 10)
	return os.WriteFile(pidFile, []byte(data), 0644)
}
