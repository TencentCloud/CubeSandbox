// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func SandboxInfo(ctx context.Context, req *types.GetCubeSandboxReq) (rsp *types.GetCubeSandboxRes) {
	if req.RequestID == "" {
		req.RequestID = uuid.New().String()
	}
	rsp = &types.GetCubeSandboxRes{
		RequestID: req.RequestID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	log.G(ctx).Infof("GetSandboxInfo:%+v", utils.InterfaceToString(req))
	if req.SandboxID != "" {
		if ret := normalizeSandboxIDInReq(ctx, &req.SandboxID); ret != nil {
			rsp.Ret = ret
			return
		}
	}
	defer func() {
		if log.IsDebug() {
			log.G(ctx).Debugf("GetSandboxInfo_rsp:%+v", utils.InterfaceToString(rsp))
		} else if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			log.G(ctx).WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Warnf("GetSandboxInfo fail:%+v", utils.InterfaceToString(rsp))
		}
	}()

	start := time.Now()
	rt := CubeLog.GetTraceInfo(ctx).DeepCopy()
	rt.Callee = constants.CubeLet
	defer func() {
		rt.Cost = time.Since(start)
		rt.RetCode = int64(rsp.Ret.RetCode)
		rt.CalleeAction = "Info"
		CubeLog.Trace(rt)
	}()

	cubeletReq := &cubebox.ListCubeSandboxRequest{}
	endpoint, locatedHost, rec, ok := checkValidAndGetReq(ctx, req, cubeletReq, rsp)
	if !ok {
		return
	}
	rt.CalleeEndpoint = endpoint
	if endpoint != "" {
		if err := doget(ctx, endpoint, cubeletReq, rsp); err != nil {
			setError(errorcode.ErrorCode_ReqCubeAPIFailed, rsp)
			return
		}
	}

	// Pause binding overlays status onto the node view. It does not replace
	// identity fields. A shimless binding whose node cannot be asked is
	// rendered from the persisted create spec.
	if applyPauseBindingToInfo(ctx, req, rsp, rec, locatedHost) {
		if err := markPausedExposedPort(ctx, req, rsp); err != nil {
			setError(errorcode.ErrorCode_MasterParamsError, rsp)
			rsp.Ret.RetMsg = err.Error()
		}
		return
	}
	if len(rsp.Data) == 0 {
		setError(errorcode.ErrorCode_NotFoundAtCubelet, rsp)
		return
	}
	if err := decorateSandboxInfo(ctx, req, rsp); err != nil {
		setError(errorcode.ErrorCode_MasterParamsError, rsp)
		rsp.Ret.RetMsg = err.Error()
		return
	}
	return
}

func setError(code errorcode.ErrorCode, rsp *types.GetCubeSandboxRes) string {
	rsp.Ret.RetCode = int(code)
	rsp.Ret.RetMsg = code.String()
	return ""
}

// sandboxInfoLookupDeps keeps external lookups injectable so tests don't rely
// on toolchain-sensitive monkey patching.
type sandboxInfoLookupDeps struct {
	getPauseBinding    func(context.Context, string) (*pausesnap.Record, error)
	getSandboxProxyMap func(context.Context, string) (*basetypes.SandboxProxyMap, bool)
	getNode            func(string) (*node.Node, bool)
	getNodesByIP       func(string) (*node.Node, bool)
	getCubeletAddr     func(string) string
}

// checkValidAndGetReq locates the cubelet that should answer an Info query.
//
// ok is false when rsp already carries the error. An empty endpoint with ok
// means the node cannot be asked, but a shimless pause binding can still be
// rendered from Master. rec is the pause binding read for this sandbox, or
// nil when there is none; callers must not read it again.
func checkValidAndGetReq(ctx context.Context, req *types.GetCubeSandboxReq, cubeletReq *cubebox.ListCubeSandboxRequest,
	rsp *types.GetCubeSandboxRes) (endpoint, locatedHost string, rec *pausesnap.Record, ok bool) {
	return checkValidAndGetReqWithDeps(ctx, req, cubeletReq, rsp, sandboxInfoLookupDeps{
		getPauseBinding:    pausesnap.GetBySandbox,
		getSandboxProxyMap: localcache.GetSandboxProxyMap,
		getNode:            localcache.GetNode,
		getNodesByIP:       localcache.GetNodesByIp,
		getCubeletAddr:     cubelet.GetCubeletAddr,
	})
}

func checkValidAndGetReqWithDeps(ctx context.Context, req *types.GetCubeSandboxReq, cubeletReq *cubebox.ListCubeSandboxRequest,
	rsp *types.GetCubeSandboxRes, deps sandboxInfoLookupDeps) (endpoint, locatedHost string, rec *pausesnap.Record, ok bool) {
	if req.SandboxID == "" && req.HostID == "" {
		setError(errorcode.ErrorCode_MasterParamsError, rsp)
		return "", "", nil, false
	}

	if req.SandboxID != "" {
		cubeletReq.Id = &req.SandboxID
		rec = lookupPauseBindingWith(ctx, req.SandboxID, deps.getPauseBinding)
	}

	var (
		n     *node.Node
		exist bool
	)
	if req.HostID != "" {
		n, exist = deps.getNode(req.HostID)
		if !exist || n == nil {
			setError(errorcode.ErrorCode_NotFound, rsp)
			return "", "", nil, false
		}
		locatedHost = n.IP
	} else {
		locatedHost = cachedSandboxHostIPWith(ctx, req.SandboxID, deps.getSandboxProxyMap)
		if locatedHost == "" && rec != nil {
			locatedHost = strings.TrimSpace(rec.NodeIP)
		}
		if locatedHost == "" {
			setError(errorcode.ErrorCode_NotFound, rsp)
			return "", "", nil, false
		}
		n, exist = deps.getNodesByIP(locatedHost)
	}

	if !exist || n == nil || !n.Healthy {
		// A caller-pinned host keeps the old error. An unpinned Info of a
		// shimless pause is answered from Master only when the located host is
		// the binding's own node. A cache entry that names some other node
		// (leftover READY after a cross-node resume) stays an error, so a
		// running sandbox is not reported paused while that node is down.
		if req.HostID == "" && rec != nil && isShimlessPauseStatus(rec.Status) && pauseBindingOnHost(rec, locatedHost) {
			return "", locatedHost, rec, true
		}
		if !exist {
			setError(errorcode.ErrorCode_NotFound, rsp)
		} else {
			setError(errorcode.ErrorCode_CubeletUnHealthy, rsp)
		}
		return "", "", nil, false
	}
	return deps.getCubeletAddr(locatedHost), locatedHost, rec, true
}

// cachedSandboxHostIPWith returns where the sandbox was last seen running. It
// wins over the pause binding's node: after a cross-node resume whose binding
// cleanup failed, the binding still names the origin node.
func cachedSandboxHostIPWith(ctx context.Context, sandboxID string,
	getSandboxProxyMap func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) string {
	if v := localcache.GetSandboxCache(sandboxID); v != nil {
		return v.HostIP
	}
	if proxyMap, ok := getSandboxProxyMap(ctx, sandboxID); ok && proxyMap != nil {
		return proxyMap.HostIP
	}
	return ""
}

func lookupPauseBindingWith(ctx context.Context, sandboxID string,
	getPauseBinding func(context.Context, string) (*pausesnap.Record, error)) *pausesnap.Record {
	rec, err := getPauseBinding(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, pausesnap.ErrNotFound) && !errors.Is(err, pausesnap.ErrNotReady) {
			log.G(ctx).Warnf("GetSandboxInfo: read pause binding %s: %v", sandboxID, err)
		}
		return nil
	}
	if rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
		return nil
	}
	return rec
}

func doget(ctx context.Context, calleep string, cubeletReq *cubebox.ListCubeSandboxRequest,
	rsp *types.GetCubeSandboxRes) error {
	cubeRsp, err := cubelet.List(ctx, calleep, cubeletReq)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		rsp.Ret.RetMsg = err.Error()
		return err
	}

	for _, sandbox := range cubeRsp.GetItems() {
		one := &types.SandboxData{
			SandboxID:   sandbox.GetId(),
			NameSpace:   sandbox.GetNamespace(),
			ErrorReason: sandbox.GetErrorReason(),
		}
		sandboxLabels := cloneStringMap(sandbox.GetLabels())

		for _, container := range sandbox.GetContainers() {
			if container.GetId() == sandbox.GetId() {
				one.Status = int32(container.GetState())
				sandboxLabels = sandboxViewLabels(sandboxLabels, container.GetLabels())
			}
			containerInfo := &types.ContainerInfo{
				Name:        getContainerName(container.GetLabels()),
				ContainerID: container.GetId(),
				Status:      int32(container.GetState()),
				Image:       container.GetImage(),
				CreateAt:    container.GetCreatedAt(),
				Cpu:         container.GetResources().GetCpu(),
				Mem:         container.GetResources().GetMem(),
				CpuMilli:    parseCPUMilli(container.GetResources().GetCpu()),
				MemoryMiB:   parseMemoryMiB(container.GetResources().GetMem()),
				Type:        container.GetType(),
				PauseAt:     container.GetPausedAt(),
			}
			one.Containers = append(one.Containers, containerInfo)
		}
		templateID := templateIDFromLabels(sandboxLabels)
		one.TemplateID = templateID
		one.Annotations = buildAnnotationsFromLabels(sandboxLabels)
		one.Labels = sandboxLabels
		one.CreateAt = sandbox.GetCreatedAt()
		one.EndAt = LookupSandboxEndAt(ctx, sandbox.GetId())
		one.VolumeMounts = volumeMountsToContainerInfo(collectVolumeMountsFromContainers(sandbox.GetContainers()))
		rsp.Data = append(rsp.Data, one)
	}
	return nil
}

func decorateSandboxInfo(ctx context.Context, req *types.GetCubeSandboxReq, rsp *types.GetCubeSandboxRes) error {
	if len(rsp.Data) == 0 {
		return nil
	}
	enrichSandboxInfoRestart(ctx, rsp.Data)
	specs := decorateSandboxConfig(ctx, rsp.Data, nil)
	if req.HostID != "" {
		for _, item := range rsp.Data {
			item.HostID = req.HostID
		}
	}
	if req.SandboxID == "" {
		return nil
	}
	if item := findSandboxData(rsp.Data, req.SandboxID); item != nil {
		decorateSandboxQos(ctx, item, specs[item.SandboxID])
	}
	proxyMap, ok := localcache.GetSandboxProxyMap(ctx, req.SandboxID)
	if !ok || proxyMap == nil {
		return nil
	}
	if n, exist := localcache.GetNodesByIp(proxyMap.HostIP); exist {
		for _, item := range rsp.Data {
			item.HostID = n.ID()
		}
	}
	for _, item := range rsp.Data {
		item.HostIP = proxyMap.HostIP
		item.SandboxIP = proxyMap.SandboxIP
	}
	if req.ContainerPort == 0 {
		return nil
	}
	endpoint, err := ResolveExposedPortEndpoint(constants.GetHostIP(ctx), proxyMap, req.ContainerPort)
	if errors.Is(err, ErrExposedPortUnavailable) {
		// The route lost its dial fields (pause or eviction). Only a port the
		// sandbox actually exposed gets the additive 200/available=false
		// answer; an unexposed port must keep returning the 404 path.
		if exposed, known := specExposesPort(loadSandboxSpec(ctx, req.SandboxID), req.ContainerPort); known && !exposed {
			return fmt.Errorf("container port %d is not exposed by sandbox %s", req.ContainerPort, req.SandboxID)
		}
		for _, item := range rsp.Data {
			item.RequestedContainerPort = req.ContainerPort
			item.ExposedPortUnavailableReason = ExposedPortUnavailable
		}
		return nil
	}
	if err != nil {
		return err
	}
	for _, item := range rsp.Data {
		item.HostIP = endpoint.HostIP
		item.SandboxIP = endpoint.SandboxIP
		item.RequestedContainerPort = endpoint.ContainerPort
		item.ExposedPortEndpoint = endpoint.Address
		item.ExposedPortMode = endpoint.Mode
		item.ExposedPortHostPort = endpoint.HostPort
	}
	return nil
}

// decorateSandboxConfig echoes the persisted lifecycle/network config from one
// spec read and returns the specs so QoS reuses the same rows. When preloaded
// is non-nil the caller already holds the spec and no read happens.
func decorateSandboxConfig(ctx context.Context, items []*types.SandboxData,
	preloaded map[string]*types.CreateCubeSandboxReq) map[string]*types.CreateCubeSandboxReq {
	specs := preloaded
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			ids = append(ids, item.SandboxID)
		}
	}
	if specs == nil {
		var err error
		specs, err = sandboxspec.GetMany(ctx, ids)
		if err != nil && !errors.Is(err, sandboxspec.ErrSandboxSpecStoreNotReady) {
			log.G(ctx).Warnf("GetSandboxInfo: batch read sandbox specs: %v", err)
		}
	}
	applySandboxConfig(items, specs, LookupSandboxDeadlines(ctx, ids))
	return specs
}

func applySandboxConfig(items []*types.SandboxData, specs map[string]*types.CreateCubeSandboxReq, deadlines map[string]DeadlineInfo) {
	for _, item := range items {
		if item == nil {
			continue
		}
		d := deadlines[item.SandboxID]
		if d.Found {
			item.EndAt = d.EndAtMs
		}
		item.EndAtStatus = endAtStatusFor(item.EndAt, d)
		spec, ok := specs[item.SandboxID]
		if !ok {
			continue
		}
		item.AutoPause = &spec.AutoPause
		item.AutoResume = &spec.AutoResume
		item.CubeNetworkConfig = echoNetworkConfig(spec.CubeNetworkConfig)
	}
}

// endAtStatusFor derives the status from the live lifecycle metadata, never
// from the create-time spec: a later set-timeout rewrites only the metadata,
// so the spec can claim -1 long after the sandbox gained a deadline. itemEndAt
// is the deadline already known to the caller; it covers the case where the
// metadata batch could not be read but the item still carries a deadline.
func endAtStatusFor(itemEndAt int64, d DeadlineInfo) string {
	if d.Found {
		if d.EndAtMs > 0 {
			return types.EndAtStatusDeadline
		}
		if d.TimeoutSeconds != nil && *d.TimeoutSeconds == types.NeverTimeout {
			return types.EndAtStatusNever
		}
		return types.EndAtStatusUnknown
	}
	// Metadata unreadable: the item's own deadline, when present, still
	// proves a deadline. Nothing proves "never", so it is unknown.
	if itemEndAt > 0 {
		return types.EndAtStatusDeadline
	}
	return types.EndAtStatusUnknown
}

// decorateSandboxQos reports the QoS configuration of one sandbox. The
// persisted create request is authoritative; when it is missing or carries no
// QoS annotations, the template configuration is used as a fallback.
func decorateSandboxQos(ctx context.Context, item *types.SandboxData, spec *types.CreateCubeSandboxReq) {
	if item == nil {
		return
	}
	if spec != nil {
		item.ConfiguredQos = parseSandboxQosAnnotations(ctx, item.SandboxID, spec.Annotations)
	}
	if item.ConfiguredQos == nil && item.TemplateID != "" {
		if configured, err := lookupTemplateQos(ctx, item.TemplateID); err == nil && configured != nil {
			item.ConfiguredQos = configured
		}
	}
}

// parseSandboxQosAnnotations parses the two template-managed annotations
// independently so one malformed section does not hide the other.
func parseSandboxQosAnnotations(ctx context.Context, sandboxID string, annotations map[string]string) *qos.Config {
	network, networkErr := qos.ParseAnnotation(annotations[constants.CubeAnnotationsNetWork])
	if networkErr != nil {
		log.G(ctx).Warnf("failed to parse %s for sandbox %s: %v", constants.CubeAnnotationsNetWork, sandboxID, networkErr)
	}
	blockIO, blockIOErr := qos.ParseBlockIOAnnotation(annotations[constants.CubeAnnotationsBlkQos])
	if blockIOErr != nil {
		log.G(ctx).Warnf("failed to parse %s for sandbox %s: %v", constants.CubeAnnotationsBlkQos, sandboxID, blockIOErr)
	}
	if network == nil && blockIO == nil {
		return nil
	}
	configured := &qos.Config{BlockIO: blockIO}
	if network != nil {
		configured.Network = network.Network
	}
	return configured
}

func getContainerName(label map[string]string) string {
	const containerNameKey = "io.kubernetes.cri.container-name"
	if name, ok := label[containerNameKey]; ok {
		return name
	}
	return ""
}

// applyPauseBindingToInfo lets the pause binding decide the reported status
// of an Info view without replacing its identity. It returns true when it
// has produced the final response.
func applyPauseBindingToInfo(ctx context.Context, req *types.GetCubeSandboxReq,
	rsp *types.GetCubeSandboxRes, rec *pausesnap.Record, locatedHost string) bool {
	if rec == nil || req == nil || rsp == nil || req.SandboxID == "" {
		return false
	}
	item := findSandboxData(rsp.Data, req.SandboxID)
	synthesized := false
	var loadedSpec *types.CreateCubeSandboxReq
	var observed int32
	if item != nil {
		observed = item.Status
	}
	view := decidePauseView(rec, observed, item != nil)
	switch {
	case view.stale:
		recordStalePauseBinding(ctx, "info", req.SandboxID, rec)
		return false
	case !view.override:
		// No observation and a binding status we do not synthesize (unknown
		// status): leave the response alone so Info can report not found.
		if item == nil {
			return false
		}
		item.Annotations = overlayPauseAnnotations(item.Annotations, rec, "")
		return false
	}
	if item == nil {
		// The caller named a host that does not hold this binding. An empty
		// list from that host means the sandbox is not there; do not invent a
		// paused sandbox and stamp the caller's host on it. An unpinned Info
		// synthesizes only when the host we actually asked is the binding's
		// node. A cache entry that names some other node stays not-found, even
		// when that node is healthy and returns no row.
		if req.HostID != "" && !pauseBindingOnHost(rec, req.HostID) {
			return false
		}
		if req.HostID == "" && !pauseBindingOnHost(rec, locatedHost) {
			return false
		}
		synthesized = true
		loadedSpec = loadSandboxSpec(ctx, req.SandboxID)
		if loadedSpec == nil {
			recordPauseViewWithoutSpec("info")
		}
		item = sandboxDataFromSpec(req.SandboxID, loadedSpec)
		item.EndAt = LookupSandboxEndAt(ctx, req.SandboxID)
		// The binding only knows when the pause happened; the durable spec
		// carries when the sandbox was created.
		if ts, err := sandboxspec.GetCreatedAt(ctx, req.SandboxID); err == nil && !ts.IsZero() {
			item.CreateAt = ts.UnixNano()
		}
	}
	setSandboxDataStatus(item, view.status)
	item.Annotations = overlayPauseAnnotations(item.Annotations, rec, view.pauseErr)
	setPauseLocation(ctx, req, item, rec)
	rsp.Data = []*types.SandboxData{item}
	// The pause overlay replaced rsp.Data, so re-apply the config echo. The
	// synthesized branch already holds the spec; reuse it instead of reading
	// the same row again.
	var preloaded map[string]*types.CreateCubeSandboxReq
	if synthesized && loadedSpec != nil {
		preloaded = map[string]*types.CreateCubeSandboxReq{item.SandboxID: loadedSpec}
	}
	if item != nil {
		decorateSandboxConfig(ctx, rsp.Data, preloaded)
	}
	if rsp.Ret == nil {
		rsp.Ret = &types.Ret{}
	}
	rsp.Ret.RetCode = int(errorcode.ErrorCode_Success)
	rsp.Ret.RetMsg = errorcode.ErrorCode_Success.String()
	return true
}

func pauseBindingOnHost(rec *pausesnap.Record, hostID string) bool {
	hostID = strings.TrimSpace(hostID)
	if rec == nil || hostID == "" {
		return false
	}
	return rec.NodeID == hostID || rec.NodeIP == hostID
}

// markPausedExposedPort answers an exposed-port lookup for a sandbox whose
// pause binding decided the view. A paused sandbox has released its host
// ports and sandbox IP, so an exposed port is reported unavailable instead of
// missing. A port the persisted spec does not expose is still an error.
func markPausedExposedPort(ctx context.Context, req *types.GetCubeSandboxReq, rsp *types.GetCubeSandboxRes) error {
	if req == nil || rsp == nil || req.ContainerPort <= 0 {
		return nil
	}
	item := findSandboxData(rsp.Data, req.SandboxID)
	if item == nil {
		return nil
	}
	if exposed, known := specExposesPort(loadSandboxSpec(ctx, req.SandboxID), req.ContainerPort); known && !exposed {
		return fmt.Errorf("container port %d is not exposed by sandbox %s", req.ContainerPort, req.SandboxID)
	}
	item.RequestedContainerPort = req.ContainerPort
	switch item.Status {
	case int32(cubebox.ContainerState_CONTAINER_PAUSED), int32(cubebox.ContainerState_CONTAINER_PAUSING):
		item.ExposedPortUnavailableReason = ExposedPortUnavailablePaused
	default:
		item.ExposedPortUnavailableReason = ExposedPortUnavailable
	}
	return nil
}

// specExposesPort reports whether the sandbox exposes port. It mirrors the
// create-time getExposedPorts fallback: when the persisted spec has no
// com.exposed_ports annotation (normal for deployments relying on
// CubeletConf.ExposedPortList), ExposedPortList is consulted instead. known is
// false only when neither source can tell, i.e. the spec could not be read.
func specExposesPort(spec *types.CreateCubeSandboxReq, port int32) (exposed, known bool) {
	if spec == nil {
		return false, false
	}
	portStr := strconv.Itoa(int(port))
	raw, ok := spec.Annotations[constants.AnnotationsExposedPort]
	if !ok || strings.TrimSpace(raw) == "" {
		cfg := config.GetConfig()
		if cfg == nil || cfg.CubeletConf.ExposedPortList == nil {
			return false, false
		}
		for _, p := range cfg.CubeletConf.ExposedPortList {
			if strings.TrimSpace(p) == portStr {
				return true, true
			}
		}
		return false, true
	}
	for _, p := range strings.Split(raw, ":") {
		if strings.TrimSpace(p) == portStr {
			return true, true
		}
	}
	return false, true
}

func findSandboxData(items []*types.SandboxData, sandboxID string) *types.SandboxData {
	for _, item := range items {
		if item != nil && item.SandboxID == sandboxID {
			return item
		}
	}
	return nil
}

func loadSandboxSpec(ctx context.Context, sandboxID string) *types.CreateCubeSandboxReq {
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) &&
			!errors.Is(err, sandboxspec.ErrSandboxSpecStoreNotReady) {
			log.G(ctx).Warnf("GetSandboxInfo: read sandbox spec %s: %v", sandboxID, err)
		}
		return nil
	}
	return spec
}

// setPauseLocation reports where the sandbox lives. A shimless binding names
// the node holding the pause package; otherwise the proxy map does.
func setPauseLocation(ctx context.Context, req *types.GetCubeSandboxReq, item *types.SandboxData, rec *pausesnap.Record) {
	if item == nil || rec == nil {
		return
	}
	proxyMap, ok := localcache.GetSandboxProxyMap(ctx, req.SandboxID)
	hostIP := ""
	if isShimlessPauseStatus(rec.Status) {
		hostIP = strings.TrimSpace(rec.NodeIP)
	}
	if hostIP == "" && ok && proxyMap != nil {
		hostIP = proxyMap.HostIP
	}
	if ok && proxyMap != nil && strings.TrimSpace(proxyMap.HostIP) == hostIP {
		item.SandboxIP = proxyMap.SandboxIP
	}
	item.HostIP = hostIP
	if n, exist := localcache.GetNodesByIp(hostIP); exist && n != nil {
		item.HostID = n.ID()
	} else if isShimlessPauseStatus(rec.Status) {
		item.HostID = rec.NodeID
	}
	if req.HostID != "" {
		item.HostID = req.HostID
	}
}
