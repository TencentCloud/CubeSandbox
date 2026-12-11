// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package constants contains all of the application wide constant values used throughout Cube Master.
package constants

const (
	SelectorPreFilterID     = "PreFilter"
	SelectorBackoffFilterID = "Backoff"
	SelectorFilterID        = "Filter"
	SelectorScoreID         = "Score"
	SelectorPostScoreID     = "PostScore"
)

const (
	SelectCtxReqKey    = "create_req"
	SelectCtxConfKey   = "select_conf"
	SelectCtxResCpuKey = "create_res_cpu"
	SelectCtxResMemKey = "create_res_mem"
)

const (
	AnnotationsNetID            = "com.netid"
	AnnotationsInvokePort       = "com.invoke_port"
	AnnotationsExposedPort      = "com.exposed_ports"
	AnnotationsVIPs             = "com.vips"
	AnnotationsDebug            = "com.cube.debug"
	AnnotationsCollectMemOnExit = "com.cube.collect_memory"

	AnnotationsNodeAffinityClusterLabel = "com.nodeaffinity.cluster.label"

	AnnotationsNodeAffinityInstanceType = "com.nodeaffinity.instancetype"

	AnnotationsNodeAffinitySelector = "com.nodeaffinity.selector"
)

const (
	CubeAnnotationsPrefix                   = "cube.master"
	CubeAnnotationsVIPs                     = "cube.master.vips"
	CubeAnnotationsBlkQos                   = "cube.master.blk.qos"
	CubeAnnotationsFSQos                    = "cube.master.fs.qos"
	CubeAnnotationsNetWork                  = "cube.master.net"
	CubeAnnotationsImageName                = "cube.master.image.username"
	CubeAnnotationsImageToken               = "cube.master.image.token"
	CubeAnnotationsInsVirtualPrivateCloud   = "cube.master.instance.virtual_private_cloud"
	CubeAnnotationsInsDataDisk              = "cube.master.instance.data_disk"
	CubeAnnotationsInsUserData              = "cube.master.instance.user_data"
	CubeAnnotationsInsType                  = "cube.master.instance.type"
	CubeAnnotationsKillReason               = "cube.master.instance.kill_reason"
	CubeAnnotationsInsSecurityGroupIDS      = "cube.master.instance.sg_ids"
	CubeAnnotationsInsRetainIP              = "cube.master.instance.retain_ip"
	CubeAnnotationsInsRegion                = "cube.master.instance.region"
	CubeAnnotationsInsHostIP                = "cube.master.instance.host_ip"
	CubeAnnotationsInsHostUUID              = "cube.master.instance.host_uuid"
	CubeAnnotationsInsHostCpuTotal          = "cube.master.instance.host_cpu_total"
	CubeAnnotationsInsHostVirtualQuotaArray = "cube.master.instance.host_virtual_quota_array"
	CubeAnnotationsPICMode                  = "cube.master.instance.pic_mode"
	CubeAnnotationsDisableVmCgroup          = "cube.master.disable_vm_cgroup"
	CubeAnnotationsDisableHostCgroup        = "cube.master.disable_host_cgroup"
	CubeAnnotationsUpdateAction             = "cube.master.update_action"
	CubeAnnotationsTerminateFatalEvent      = "cube.master.terminate_fatal_event"
	CubeAnnotationsCloadPrefix              = "cloud.tencent.com"
	CubeAnnotationsNumaNode                 = "cube.master.instance.numa_node"
	CubeAnnotationsFallbackToSlowPath       = "cube.master.fallback_to_slow_path"
	CubeAnnotationsSystemDiskSize           = "cube.master.system_disk_size"

	CubeAnnotationsAppSnapshotCreate       = "cube.master.appsnapshot.create"
	CubeAnnotationAppSnapshotTemplateID    = "cube.master.appsnapshot.template.id"
	CubeAnnotationJFSTemplateVariantID     = "cube.master.jfs.template.variant.id"
	CubeAnnotationJFSTemplateVariantPolicy = "cube.master.jfs.template.variant.policy"
	// CubeAnnotationAppSnapshotTemplateAlias carries the template display_name
	// (the alias) onto the sandbox so CubeAPI can echo it without a lookup.
	CubeAnnotationAppSnapshotTemplateAlias   = "cube.master.appsnapshot.template.alias"
	CubeAnnotationAppSnapshotVersion         = "cube.master.appsnapshot.version"
	CubeAnnotationAppSnapshotTemplateVersion = "cube.master.appsnapshot.template.version"
	CubeAnnotationRuntimeSnapshotID          = "cube.master.runtime.snapshot.id"
	// CubeAnnotationDesiredSandboxID asks Cubelet createid to reuse this
	// sandbox ID (Resume-from-pause same-ID recreate).
	CubeAnnotationDesiredSandboxID = "cube.master.desired.sandbox.id"
	// CubeAnnotationRootfsGeneration selects the on-disk rootfs generation
	// for a cross-node rebuild.
	CubeAnnotationRootfsGeneration = "cube.master.rootfs.gen"
	// CubeAnnotationRestoreRootfsOnly asks a full-snapshot or template restore
	// to cold-boot from the rootfs artifact alone.
	CubeAnnotationRestoreRootfsOnly = "cube.master.restore.rootfs_only"
	// CubeAnnotationPauseSnapshotID is the pause snapshot id allocated by
	// Master (same snap-* format as normal snapshots). DB Kind=pause_snapshot;
	// Cubelet only keeps the local catalog under that id.
	CubeAnnotationPauseSnapshotID = "cube.master.pause.snapshot.id"
	// CubeAnnotationPauseAbortedSnapshotID is a Cubelet-local GC handle for a
	// busy-reject pause attempt whose CoW cleanup failed. User Create must not
	// set it (see checkAndGetAnnotation).
	CubeAnnotationPauseAbortedSnapshotID = "cube.master.pause.aborted.snapshot.id"
	// CubeAnnotationLaunchMemorySnapshotID is the start-image id Cubelet
	// stamps once. User Create must not set it (see checkAndGetAnnotation).
	CubeAnnotationLaunchMemorySnapshotID = "cube.master.launch.memory.snapshot.id"
	// CubeAnnotationRuntimeRestoreSnapshotID is the memory image the VM was
	// last restored from. User Create must not set it.
	CubeAnnotationRuntimeRestoreSnapshotID         = "cube.master.runtime.restore.snapshot.id"
	CubeAnnotationRuntimeRestoreSnapshotAttachedAt = "cube.master.runtime.restore.snapshot.attached_at"
	// CubeAnnotationStorageBackend is the CoW backend Master passes to Cubelet
	// on Pause / Commit (xfs｜s3). Empty means xfs.
	CubeAnnotationStorageBackend = "cube.master.storage.backend"
	// CubeAnnotationSnapshotRemoteUUIDs is the JSON blob of remote
	// volume uuids (rootfs/memory/metadata) for cubecow_import_lvol.
	CubeAnnotationSnapshotRemoteUUIDs = "cube.master.snapshot.remote_uuids"
	// CubeAnnotationSnapshotAllowNonLocal lets the scheduler pick a node that
	// does not already hold a local replica. Set on S3 remote_ready cross-node
	// from-snapshot Create. Value is the literal "true". This is an input to
	// placement; the outcome is CubeAnnotationSnapshotCrossNode.
	CubeAnnotationSnapshotAllowNonLocal = "cube.master.snapshot.allow_nonlocal"
	// CubeAnnotationSnapshotCrossNode tells Cubelet that placement did land
	// this restore off the package's node, so the package has to be imported
	// from S3 before it can be used. Value is the literal "true". Only Master
	// knows this, and it is a fact about the chosen node, not a permission.
	CubeAnnotationSnapshotCrossNode = "cube.master.snapshot.cross_node"
	// CubeAnnotationPauseKeepTombstone is used by Cubelet's in-process Destroy
	// after PauseToSnapshot (Master no longer issues a separate Destroy RPC).
	CubeAnnotationPauseKeepTombstone = "cube.pause.keep_tombstone"
	// CubeAnnotationPauseDeleteTombstone removes the PAUSED CubeBox store row
	// when the user deletes a paused sandbox.
	CubeAnnotationPauseDeleteTombstone = "cube.pause.delete_tombstone"
	// CubeAnnotationPauseError surfaces a terminal Pause failure on Info/List
	// (sandbox record kept; Resume rejected). Pause snaps stay internal.
	CubeAnnotationPauseError                = "cube.pause.error"
	CubeAnnotationRuntimeSnapshotAttachedAt = "cube.master.runtime.snapshot.attached_at"
	CubeAnnotationRootfsArtifactID          = "cube.master.rootfs.artifact.id"
	CubeAnnotationRootfsArtifactJobID       = "cube.master.rootfs.artifact.job_id"
	CubeAnnotationRootfsArtifactURL         = "cube.master.rootfs.artifact.url"
	CubeAnnotationRootfsArtifactToken       = "cube.master.rootfs.artifact.token"
	CubeAnnotationRootfsArtifactDirectURL   = "cube.master.rootfs.artifact.direct_url"
	CubeAnnotationRootfsArtifactSHA256      = "cube.master.rootfs.artifact.sha256"
	CubeAnnotationRootfsArtifactSizeBytes   = "cube.master.rootfs.artifact.size_bytes"
	CubeAnnotationWritableLayerSize         = "cube.master.rootfs.writable_layer_size"
	CubeAnnotationTemplateSpecFingerprint   = "cube.master.template.spec_fingerprint"

	// CubeAnnotationRootfsFormat is the rootfs format of the artifact: "erofs"
	// for a layered EROFS artifact, absent (or "ext4") for an ext4 image.
	CubeAnnotationRootfsFormat = "cube.master.rootfs.format"
	// CubeAnnotationRootfsManifestURL is where a node fetches the rootfs
	// manifest of an EROFS artifact; object URLs derive from it
	// (rootfsmanifest.ObjectURL).
	CubeAnnotationRootfsManifestURL = "cube.master.rootfs.manifest.url"
	// CubeAnnotationRootfsManifestDigest is the digest of the canonical rootfs
	// manifest the node must find at the manifest URL.
	CubeAnnotationRootfsManifestDigest = "cube.master.rootfs.manifest.digest"

	// CubeAnnotationCreateTimeEnvVars stores the serialized create-time env map
	// that CubeMaster passes to cubelet for envd initialization.
	CubeAnnotationCreateTimeEnvVars = "cube.master.internal.create_time_env_vars"
	// CubeAnnotationRuntimeCAEnv stores template CA defaults for envd commands.
	CubeAnnotationRuntimeCAEnv  = "cube.master.runtime.ca_env"
	CubeAnnotationEnableIvshmem = "cube.master.enable_ivshmem"
	CubeAnnotationCgroupMode    = "cube.master.cgroup_mode"
	// CubeAnnotationVMKernelCmdlineAppend carries guest kernel cmdline params as a JSON array.
	CubeAnnotationVMKernelCmdlineAppend = "cube.vm.kernel.cmdline.append"

	// VM hotplug capacity and snapshot boot-spec annotations for dynamic
	// sandbox CPU/memory resize after snapshot restore.
	CubeAnnotationVMMaxCPU           = "cube.master.vm.max_cpu"
	CubeAnnotationVMMaxMemoryMB      = "cube.master.vm.max_memory_mb"
	CubeAnnotationVMSnapshotCPU      = "cube.master.vm.snapshot_cpu"
	CubeAnnotationVMSnapshotMemoryMB = "cube.master.vm.snapshot_memory_mb"

	CubeAnnotationsVirtiofsCache = "cube.master.virtiofs.cache"

	CubeAnnotationsInjectEnvd      = "cube.master.inject_envd"
	CubeAnnotationsInjectEnvdOptIn = "true"
	CubeEnvdInImagePath            = "/usr/local/bin/envd"
	MaxEnvdPayloadBytes            = 16 * 1024 * 1024

	// CubeAnnotationComponentsPrefix is the namespace for pre-installed
	// runtime-component metadata carried on templates/sandboxes.
	CubeAnnotationComponentsPrefix = "cube.master.components."
	// CubeAnnotationComponentEnvdVersion carries the real envd semantic version
	// collected at template-creation time and propagated to sandbox instances.
	CubeAnnotationComponentEnvdVersion = "cube.master.components.envd.version"
	// Component version annotations (dir name → version string).
	CubeAnnotationComponentCubeShimVersion   = "cube.master.components.cube-shim.version"
	CubeAnnotationComponentCubeKernelVersion = "cube.master.components.cube-kernel-scf.version"
	CubeAnnotationComponentCubeImageVersion  = "cube.master.components.cube-image.version"
	CubeAnnotationComponentCubeAgentVersion  = "cube.master.components.cube-agent.version"
)

// TemplateManagedQosAnnotationKeys lists the internal annotations owned by the
// template QoS contract. Public request paths reject them and response surfaces
// strip them; keep this as the single source of truth.
var TemplateManagedQosAnnotationKeys = []string{
	CubeAnnotationsNetWork,
	CubeAnnotationsBlkQos,
}

const (
	CubeAnnotationsUseNetFileCache = "cube.instance.use_netfile_cache"
	CubeAnnotationCollectMemOnExit = "cube.instance.collect_memory"

	UpdateActionAddDevice    = "addDevice"
	UpdateActionRemoveDevice = "removeDevice"
)

const (
	CubeExtNumaKey = "cube-ext-numa"

	CubeExtQueueKey = "cube-ext-queue"
)

const (
	CubeMasterServiceID     string = "cubemaster-service"
	CubeMasterTemplateID    string = "cubemaster-template"
	CubeMasterInnerId       string = "cubemaster-inner"
	CubeMasterNetworkGet    string = "cubemaster-network-get"
	CubeMasterScheduleId    string = "cubemaster-schedule"
	CubeboxServiceID        string = "cubebox-service"
	ExtInfoCubeE2E          string = "cube-e2e"
	CubeMasterInnerRetryID  string = "cubemaster-inner-retry"
	CubeMasterInnerHandleID string = "cubemaster-inner-handle"
	// CubeMasterPostRedisID / CubeMasterPostSpecID split the
	// post-create write phase that runs after cubelet returns into
	// the bypass-proxy Redis HSET and the sandbox_spec MySQL upsert,
	// so observers can tell which leg of the post-create work is
	// expensive on a per-request basis.
	CubeMasterPostRedisID string = "cubemaster-post-redis"
	CubeMasterPostSpecID  string = "cubemaster-post-spec"
)

const (
	CubeMasterServiceIDLocalCache = "cubemaster-nodeinfo"
	Caller                        = "X-Caller"
	CallerHostIP                  = "X-Cube-Caller-Host-IP"
	RequestID                     = "X-RequestID"
	RetCode                       = "X-RetCode"
	MySQL                         = "MySQL"
	Redis                         = "Redis"
	CubeLet                       = "CubeLet"
	ActionLoadDBAll               = "loadall"
	ActionLoadDBByIDs             = "loadbyids"
	ActionLoadDBByIndex           = "loadbyindex"
	ActionBufferHandle            = "bufferhandle"
	ActionDBCreate                = "dbcreate"
	ActionDBUpdate                = "dbupdate"
	ActionDBGetById               = "dbgetbyid"
	ActionDBDelete                = "dbdelete"
	ActionDBGetByIndex            = "dbgetbyindex"
	ActionTemplateResolve         = "templateresolve"
	ActionTemplateGetDefinition   = "templategetdefinition"
	ActionTemplateLocality        = "templatelocality"
	ActionTemplateCacheHit        = "templatecachehit"
	ActionTemplateCacheMiss       = "templatecachemiss"
	ActionTemplateLocalityHit     = "templatelocalityhit"
	ActionTemplateLocalityMiss    = "templatelocalitymiss"
	ActionTemplateReplicaFallback = "templatereplicadbfallback"
	// ActionTemplateResolve* split the integral templateresolve trace
	// (already emitted as a single ActionTemplateResolve span) into the
	// four sub-stages of dealCubeboxCreateReqWithTemplateCenter so that
	// hot-path latency can be attributed precisely:
	//   - tpl-resolve-request  : GetTemplateRequest (cache hit ≈ 0ms)
	//   - tpl-resolve-locality : EnsureTemplateLocalityReady
	//   - tpl-resolve-kind     : GetTemplateKind (now cached)
	//   - tpl-resolve-bind     : bind*Replica + snapshot view lookups
	ActionTemplateResolveRequest  = "tpl-resolve-request"
	ActionTemplateResolveLocality = "tpl-resolve-locality"
	ActionTemplateResolveKind     = "tpl-resolve-kind"
	ActionTemplateResolveBind     = "tpl-resolve-bind"
)

const (
	HeartbeatHealth                = "LIVE"
	HostStatusRunning              = "RUNNING"
	MetadataTableName              = "t_cube_host_info"
	HostTypeTableName              = "t_cube_host_type"
	HostSubInfoTableName           = "t_cube_sub_host_info"
	InstanceInfoTableName          = "t_cube_instance_info"
	InstanceUserDataTableName      = "t_cube_instance_userdata"
	NodeMetaRegistrationTable      = "t_cube_node_registration"
	NodeMetaStatusTable            = "t_cube_node_status"
	NodeComponentVersionTable      = "t_cube_node_component_version"
	TemplateDefinitionTableName    = "t_cube_template_definition"
	TemplateReplicaTableName       = "t_cube_template_replica"
	RootfsArtifactTableName        = "t_cube_rootfs_artifact"
	TemplateImageJobTableName      = "t_cube_template_image_job"
	SnapshotRuntimeRefTableName    = "t_cube_snapshot_runtime_ref"
	SnapshotRuntimeActiveTableName = "t_cube_snapshot_runtime_active"
	SandboxSpecTableName           = "t_cube_sandbox_spec"
	SandboxStatusTableName         = "t_cube_sandbox_status"
	// SnapshotTableName holds user Commit snapshots (independent of template
	// definitions). Pause bindings live in PauseSnapshotTableName.
	SnapshotTableName      = "t_cube_snapshot"
	PauseSnapshotTableName = "t_cube_pause_snapshot"
	// ArtifactNodePlacementTableName records on which nodes an ext4 rootfs
	// artifact is physically present, independent of replica lifecycle, so the
	// last-owner-cleanup / GC paths can enumerate every node that ever held an
	// artifact even after the referencing replica rows are gone.
	ArtifactNodePlacementTableName = "t_cube_artifact_node_placement"
	// RootfsBlobTableName holds every stored object of a layered EROFS rootfs
	// artifact (meta, layers, inject), with its deletion state machine.
	RootfsBlobTableName = "t_cube_rootfs_blob"
	// RootfsArtifactBlobTableName links an EROFS artifact to its blobs in
	// composite order.
	RootfsArtifactBlobTableName = "t_cube_rootfs_artifact_blob"
)

const (
	WeightFactorReqCpu                = "req_cpu"
	WeightFactorReqMem                = "req_mem"
	WeightFactorMvmNum                = "mvm_num"
	WeightFactorQuotaCpu              = "quota_cpu_usage"
	WeightFactorQuotaMem              = "quota_mem_usage"
	WeightFactorCpuUtil               = "cpu_util"
	WeightFactorMemUsage              = "mem_usage"
	WeightFactorCpuLoadUsage          = "cpu_load"
	WeightFactorMetricUpdate          = "metric_update"
	WeightFactorLocalMetricUpdate     = "metric_local_update_at"
	WeightFactorCreateConcurrentLimit = "create_concurrent_limit"
	WeightFactorRealTimeCreateNum     = "realtime_create_num"
	WeightFactorLocalCreateNum        = "local_create_num"
	WeightFactorActiveWhiteList       = "active_whitelist"
	WeightFactorNegativeWhiteList     = "negative_whitelist"
	WeightFactorDataDiskUsage         = "data_disk_usage"
	WeightFactorStorageDiskUsage      = "storage_disk_usage"
	WeightFactorSysDiskUsage          = "sys_disk_usage"
	WeightFactorImageID               = "image_id"
	WeightFactorTemplateID            = "template_id"
)

const (
	AuthCubeVersion     = "cube_version"
	AuthUserID          = "cube_user_id"
	AuthTimestamp       = "cube_timestamp"
	AuthNonce           = "cube_nonce"
	AuthSignatureMethod = "cube_sgn_method"
	AuthSignature       = "cube_signature"
)

const (
	InstanceStatePending     = "PENDING"
	InstanceStateRunning     = "RUNNING"
	InstanceStateFailed      = "LAUNCH_FAILED"
	InstanceStateStopped     = "STOPPED"
	InstanceStateShutdown    = "SHUTDOWN"
	InstanceStateTerminating = "TERMINATING"
	InstanceStateTerminated  = "TERMINATED"
)

const (
	TaskStatusRunning = "RUNNING"
	TaskStatusSuccess = "SUCCESS"
	TaskStatusFailed  = "FAILED"
)

const (
	AffinityKeyCPUType             = "kubernetes.io/cpu-type"
	AffinityKeyZone                = "topology.kubernetes.io/zone"
	AffinityKeyClusterID           = "topology.kubernetes.io/cluster-id"
	AffinityKeyDisaterRecoverGroup = "topology.kubernetes.io/disaster-recover-group-id"
	AffinityKeyMemorySize          = "kubernetes.io/memory-size"
	AffinityKeyCPUCores            = "kubernetes.io/cpu-cores"
	AffinityKeyInstanceType        = "kubernetes.io/instance-type"

	// LabelSchedulingDisabled is the control-plane reserved label that marks a
	// node as cordoned: new sandboxes must not be scheduled onto it. The only
	// legal persisted representations are key-absent (enabled) or value "true"
	// (disabled). Owned exclusively by the isolation API; Cubelet register and
	// the generic label API must never create, overwrite, or delete it.
	LabelSchedulingDisabled = "cube.cloud.tencentcloud.com/scheduling-disabled"
	// LabelSchedulingDisabledValue is the only legal value for LabelSchedulingDisabled.
	LabelSchedulingDisabledValue = "true"

	// LabelMachineType groups nodes into an operator-declared machine type.
	// The restore layer reads it: same value + same cpuid_hash lets a
	// cross-node memory restore skip the host kernel release comparison.
	// CubeOps owns writing it.
	LabelMachineType = "cube.cubesandbox.io/machine-type"

	// NodeDispositionLabel marks a node as down so control-plane destroy and
	// evacuation stop calling it. CubeOps owns writing it.
	NodeDispositionLabel = "cube.ops/disposition"
	// NodeDispositionDown is the only disposition value; an absent label means
	// the node is healthy.
	NodeDispositionDown = "down"
)

const (
	FilterVpcID = "vpc-id"

	FilterInstanceID = "instance-id"

	FilterPrivateIPAddress = "private-ip-address"

	FilterInstanceState = "instance-state"

	FilterZone = "zone"

	FilterCPUType = "cpu-type"
)

const (
	DefaultInstanceTypeName = "default"
)

const (
	RuntimeHandlerCube = "cube"
	RuntimeHandlerRunc = "runc"
)
