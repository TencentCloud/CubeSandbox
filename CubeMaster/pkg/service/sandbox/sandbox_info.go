// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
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
			// A failed dial may mean the sandbox moved; drop the cached route.
			expireResolvedRouteOnFailure(req.SandboxID, locatedHost)
			setError(errorcode.ErrorCode_ReqCubeAPIFailed, rsp)
			return
		}
	}

	// Pause binding overlays status onto the node view. It does not replace
	// identity fields. A shimless binding whose node cannot be asked is
	// rendered from the persisted create spec.
	if applyPauseBindingToInfo(ctx, req, rsp, rec, locatedHost) {
		return
	}
	if len(rsp.Data) == 0 && req.SandboxID != "" && req.HostID == "" && rec == nil {
		if err := recoverSandboxInfoRoute(ctx, req.SandboxID, locatedHost, cubeletReq, rsp); err != nil {
			setError(errorcode.ErrorCode_ReqCubeAPIFailed, rsp)
			return
		}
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

// 旧节点成功返回空时，只核对一次共享代理位置；保留显式节点和暂停绑定的语义。
func recoverSandboxInfoRoute(ctx context.Context, sandboxID, locatedHost string,
	cubeletReq *cubebox.ListCubeSandboxRequest, rsp *types.GetCubeSandboxRes) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	proxyMap, ok := localcache.GetSandboxProxyMap(ctx, sandboxID)
	if !ok || proxyMap == nil {
		return nil
	}
	hostIP := strings.TrimSpace(proxyMap.HostIP)
	if hostIP == "" || hostIP == strings.TrimSpace(locatedHost) {
		return nil
	}
	n, exists := localcache.GetNodesByIp(hostIP)
	if !exists || n == nil || !n.Healthy {
		return nil
	}
	log.G(ctx).Infof("Info: empty cached host sandbox=%s cached=%s; checking shared host=%s",
		sandboxID, locatedHost, hostIP)
	candidate := &types.GetCubeSandboxRes{Ret: &types.Ret{}}
	if err := doget(ctx, cubelet.GetCubeletAddr(hostIP), cubeletReq, candidate); err != nil {
		return err
	}
	item := findSandboxData(candidate.Data, sandboxID)
	if item == nil {
		return nil
	}
	// 以实际返回的完整实例标识为准，不能仅凭代理记录改写本地位置。
	rsp.Data = []*types.SandboxData{item}
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    hostIP,
	})
	log.G(ctx).Infof("Info: corrected cached host sandbox=%s old=%s host=%s state=%d",
		sandboxID, locatedHost, hostIP, item.Status)
	return nil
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
		if rec != nil && rec.Status == pausesnap.StatusResuming {
			// Neither the source tombstone nor a target VM proves that Resume
			// committed its route and policy. Do not advertise a connection yet.
			setError(errorcode.ErrorCode_MasterUnavailable, rsp)
			rsp.Ret.RetMsg = "sandbox resume has not been confirmed; retry later"
			return "", "", rec, false
		}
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

// cachedSandboxHostIPWith returns where the sandbox was last seen running,
// ahead of a pause binding left stale by a failed resume cleanup.
func cachedSandboxHostIPWith(ctx context.Context, sandboxID string,
	getSandboxProxyMap func(context.Context, string) (*basetypes.SandboxProxyMap, bool)) string {
	return resolveSandboxRoute(ctx, sandboxID, false, getSandboxProxyMap).Host.IP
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
		if item.Annotations != nil && strings.TrimSpace(item.Backend) == "" {
			if b := strings.TrimSpace(item.Annotations[constants.CubeAnnotationStorageBackend]); b != "" {
				item.Backend = b
			}
		}
		d := deadlines[item.SandboxID]
		if d.Found {
			item.EndAt = d.EndAtMs
		}
		item.EndAtStatus = endAtStatusFor(item.EndAt, d)
		spec, ok := specs[item.SandboxID]
		if !ok || spec == nil {
			if item.DiskSizeMB == 0 {
				item.DiskSizeMB = RootfsDiskSizeMBFromAnnotations(item.Annotations)
			}
			continue
		}
		if strings.TrimSpace(item.Backend) == "" {
			item.Backend = strings.TrimSpace(spec.Backend)
		}
		item.AutoPause = &spec.AutoPause
		item.AutoResume = &spec.AutoResume
		item.CubeNetworkConfig = echoNetworkConfig(spec.CubeNetworkConfig)
		if diskMB := RootfsDiskSizeMB(spec); diskMB > 0 {
			item.DiskSizeMB = diskMB
		} else if item.DiskSizeMB == 0 {
			item.DiskSizeMB = RootfsDiskSizeMBFromAnnotations(item.Annotations)
		}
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
		if item.Status == int32(cubebox.ContainerState_CONTAINER_PAUSING) ||
			item.Status == int32(cubebox.ContainerState_CONTAINER_PAUSED) {
			applyPauseBindingToSandboxData(item, rec)
		}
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
	applyPauseBindingToSandboxData(item, rec)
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

func applyPauseBindingToSandboxData(item *types.SandboxData, rec *pausesnap.Record) {
	if item == nil || rec == nil {
		return
	}
	item.PauseSnapshotID = strings.TrimSpace(rec.SnapshotID)
	if strings.TrimSpace(item.Backend) == "" {
		item.Backend = strings.TrimSpace(rec.Backend)
	}
	item.RemoteStatus = pausesnap.DerivedRemoteStatus(rec)
}

func pauseBindingOnHost(rec *pausesnap.Record, hostID string) bool {
	hostID = strings.TrimSpace(hostID)
	if rec == nil || hostID == "" {
		return false
	}
	return rec.NodeID == hostID || rec.NodeIP == hostID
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
