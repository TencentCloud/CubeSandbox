// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

import { api, apiWithHeaders, ApiError, ops, setTokens, clearTokens } from '@/lib/api';
import type { components } from './generated/schema';
import type {
  ClusterOverview as ClusterOverviewSchema,
  NodeView,
  VersionMatrixView,
  ComponentVersionView,
} from './admin-types';
import { MACHINE_TYPE_KEY } from '@/lib/nodeLabels';
import { ALL_SANDBOX_STATES } from '@/lib/sandboxStates';

export type ClusterOverviewDto = ClusterOverviewSchema;
export type ListedSandboxDto = components['schemas']['ListedSandbox'];
export type SandboxDetailDto = components['schemas']['SandboxDetail'];
export type SandboxSessionDto = components['schemas']['Sandbox'];
export type SandboxLogsDto = components['schemas']['SandboxLogsV2Response'];
export type SandboxLogEntry = components['schemas']['SandboxLogEntry'];
export type SandboxResumeRequest = components['schemas']['ResumedSandbox'];
export type TemplateSummaryDto = components['schemas']['TemplateSummary'];
export type TemplateDetailDto = components['schemas']['TemplateDetail'];
export type ApiNodeView = NodeView;
export type VersionMatrixDto = VersionMatrixView;
export type ComponentVersionDto = ComponentVersionView;

export interface RunningSandbox extends ListedSandboxDto {}

export interface SandboxDetail extends SandboxDetailDto {}

export interface TemplateSummary {
  templateID: string;
  /** Maps from dto.aliases[0] (CubeAPI) or dto.displayName (CubeOps, camelCased CubeMaster `display_name`). */
  displayName?: string | null;
  instanceType?: string | null;
  version?: string | null;
  status: string;
  lastError?: string | null;
  createdAt?: string | null;
  imageInfo?: string | null;
  jobID?: string | null;
  networkType?: string | null;
  allowInternetAccess?: boolean | null;
}

export interface TemplateDetail extends TemplateSummary {
  replicas: unknown[];
  createRequest?: unknown;
  networkType?: string | null;
  allowInternetAccess?: boolean | null;
  /** CoW backend (xfs|jfs|s3; s3 is deprecated and scheduled for removal in v1.0.0, use jfs). CubeMaster returns `backend`, falling back to `storage_backend`. Empty/absent means the historical xfs path. */
  backend?: string | null;
}

export interface TemplateCompatSummary {
  staleTemplates: number;
  staleReplicas: number;
  affectedNodes: number;
  missingReplicas: number;
  unknownReplicas: number;
}

export interface TemplateNodeCompat {
  nodeID: string;
  nodeIP?: string | null;
  compatStatus: 'OK' | 'STALE' | 'UNKNOWN' | 'MISSING' | string;
  boundGuestImageVersion?: string | null;
  currentGuestImageVersion?: string | null;
  boundAgentVersion?: string | null;
  currentAgentVersion?: string | null;
  boundKernelVersion?: string | null;
  currentKernelVersion?: string | null;
}

export interface TemplateCompatRow {
  templateID: string;
  instanceType?: string | null;
  overall: 'OK' | 'STALE' | 'UNKNOWN' | 'MISSING' | string;
  nodes: TemplateNodeCompat[];
}

export interface TemplateCompatMatrix {
  summary: TemplateCompatSummary;
  templates: TemplateCompatRow[];
}

export interface ClusterNodeResourcesView {
  totalCpuMilli: number;
  allocatableCpuMilli: number;
  totalMemoryMB: number;
  allocatableMemoryMB: number;
  maxMvmSlots: number;
  quotaCpu: number;
  quotaMemMB: number;
  createConcurrentNum: number;
}

export interface ClusterNodeConditionView {
  type: string;
  status: string;
  lastTransitionTime?: string | null;
  reason?: string;
  message?: string;
}

export interface ClusterNodeView {
  nodeID: string;
  hostname?: string;
  status: string;
  role?: string;
  address?: string;
  resources: ClusterNodeResourcesView;
  conditions?: ClusterNodeConditionView[];
  saturationPct: number;
  memorySaturationPct: number;
  heartbeatTime?: string | null;
  healthy: boolean;
  schedulingDisabled: boolean;
  localTemplates: string[];
  versions: ComponentVersionDto[];
  labels: Record<string, string>;
  machineType: string;
  hostFacts?: {
    cpuVendor?: string;
    cpuModel?: string;
    cpuidHash?: string;
    hostKernelRelease?: string;
    kvmModuleTaint?: string;
  } | null;
}

export interface ClusterOverview extends ClusterOverviewDto {}

export interface NodeOperationDto {
  id: number;
  node_id: string;
  type: string;
  operator?: string;
  detail?: string;
  created_at: string;
}

function mapSandbox(dto: ListedSandboxDto): RunningSandbox {
  return dto;
}

function mapSandboxDetail(dto: SandboxDetailDto): SandboxDetail {
  return dto;
}

function mapTemplateSummary(dto: TemplateSummaryDto): TemplateSummary {
  return {
    templateID: dto.templateID,
    displayName:
      dto.aliases?.[0]?.trim() ||
      (dto as unknown as { displayName?: string }).displayName?.trim() ||
      null,
    instanceType: dto.instanceType,
    version: dto.version,
    status: dto.status,
    lastError: dto.lastError,
    createdAt: dto.createdAt,
    imageInfo: dto.imageInfo,
    jobID: dto.jobID ?? null,
    networkType: (dto as unknown as { networkType?: string }).networkType ?? null,
    allowInternetAccess:
      (dto as unknown as { allowInternetAccess?: boolean }).allowInternetAccess ?? null,
  };
}

function mapTemplateDetail(dto: TemplateDetailDto): TemplateDetail {
  return {
    templateID: dto.templateID,
    instanceType: dto.instanceType,
    version: dto.version,
    status: dto.status,
    lastError: dto.lastError,
    createdAt: undefined,
    imageInfo: undefined,
    replicas: dto.replicas,
    createRequest: dto.createRequest,
    jobID: (dto as unknown as { jobID?: string }).jobID ?? null,
    networkType: (dto as unknown as { networkType?: string }).networkType ?? null,
    allowInternetAccess:
      (dto as unknown as { allowInternetAccess?: boolean }).allowInternetAccess ?? null,
    backend:
      (dto as unknown as { backend?: string }).backend?.trim() ||
      (dto as unknown as { storageBackend?: string }).storageBackend?.trim() ||
      null,
    displayName:
      dto.aliases?.[0]?.trim() ||
      (dto as unknown as { displayName?: string }).displayName?.trim() ||
      null,
  };
}

function mapNode(dto: ApiNodeView): ClusterNodeView {
  return {
    nodeID: dto.nodeID,
    hostname: undefined,
    status: dto.healthy ? 'Ready' : 'Degraded',
    role: dto.instanceType ?? undefined,
    address: dto.hostIP,
    resources: {
      totalCpuMilli: dto.capacity.cpuMilli,
      allocatableCpuMilli: dto.allocatable.cpuMilli,
      totalMemoryMB: dto.capacity.memoryMB,
      allocatableMemoryMB: dto.allocatable.memoryMB,
      maxMvmSlots: dto.maxMvmSlots,
      quotaCpu: (dto as unknown as { quotaCpu?: number }).quotaCpu ?? 0,
      quotaMemMB: (dto as unknown as { quotaMemMB?: number }).quotaMemMB ?? 0,
      createConcurrentNum:
        (dto as unknown as { createConcurrentNum?: number }).createConcurrentNum ?? 0,
    },
    conditions: dto.conditions?.map((condition) => ({
      type: condition.type,
      status: condition.status,
      lastTransitionTime: condition.lastHeartbeatTime,
      reason: condition.reason,
      message: condition.message,
    })),
    saturationPct: Math.round(dto.cpuSaturation),
    memorySaturationPct: Math.round(dto.memorySaturation),
    heartbeatTime: dto.heartbeatTime,
    healthy: dto.healthy,
    schedulingDisabled:
      (dto as unknown as { schedulingDisabled?: boolean }).schedulingDisabled ?? false,
    localTemplates: dto.localTemplates ?? [],
    versions: dto.versions ?? [],
    labels: dto.labels ?? {},
    machineType: dto.machineType || dto.labels?.[MACHINE_TYPE_KEY] || '',
    hostFacts: dto.hostFacts ?? null,
  };
}

const DEFAULT_RESUME_BODY: SandboxResumeRequest = {
  timeout: 15,
  autoPause: false,
};

export const sandboxApi = {
  list: async (params?: {
    metadata?: string;
    /** Comma-separated states; defaults to every state so exited sandboxes stay visible. */
    state?: string;
    nextToken?: string;
    limit?: number;
  }) => {
    // `GET /v2/sandboxes` paginates through the `x-next-token` response
    // header rather than the body. Follow the cursor until the backend stops
    // advertising another page so callers that want the full list (the
    // dashboard does) are not silently truncated to the first page.
    const items: ListedSandboxDto[] = [];
    let nextToken = params?.nextToken;
    for (;;) {
      const { data, headers } = await apiWithHeaders<ListedSandboxDto[]>('/v2/sandboxes', {
        params: { state: ALL_SANDBOX_STATES, ...params, nextToken },
      });
      items.push(...data);
      const token = headers.get('x-next-token');
      if (!token) break;
      nextToken = token;
    }
    return items.map(mapSandbox);
  },
  get: (id: string) => api<SandboxDetailDto>(`/sandboxes/${id}`).then(mapSandboxDetail),
  kill: (id: string) => api<void>(`/sandboxes/${id}`, { method: 'DELETE' }),
  pause: (id: string) => api<void>(`/sandboxes/${id}/pause`, { method: 'POST' }),
  // A resume that outlasts the request budget answers 202: it may still be
  // running on the server, so report that instead of a finished resume.
  resume: async (id: string, body: SandboxResumeRequest = DEFAULT_RESUME_BODY) => {
    const { data, status } = await apiWithHeaders<SandboxSessionDto>(`/sandboxes/${id}/resume`, {
      method: 'POST',
      body: JSON.stringify(body),
    });
    if (status === 202) {
      const message =
        (data && typeof data === 'object' && 'message' in data && String(data.message)) ||
        'The resume is still in progress';
      throw new ApiError(202, message, data);
    }
  },
  setTimeout: (id: string, seconds: number) =>
    api<void>(`/sandboxes/${id}/timeout`, {
      method: 'POST',
      body: JSON.stringify({ timeout: seconds }),
    }),
  logs: (
    id: string,
    params?: {
      cursor?: number;
      cursorSeq?: number;
      tail?: boolean;
      limit?: number;
      direction?: string;
    },
  ) => api<SandboxLogsDto>(`/v2/sandboxes/${id}/logs`, { params }),
  create: (body: { templateID: string; timeout?: number; metadata?: Record<string, string> }) =>
    api<SandboxSessionDto>('/sandboxes', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
};

export const templateApi = {
  list: () =>
    api<TemplateSummaryDto[]>('/templates').then((items) => items.map(mapTemplateSummary)),
  get: (id: string) => api<TemplateDetailDto>(`/templates/${id}`).then(mapTemplateDetail),
  create: (body: {
    templateID?: string;
    image: string;
    alias?: string;
    backend?: string;
    instanceType?: string;
    writableLayerSize?: string;
    exposedPorts?: number[];
    probePort?: number;
    probePath?: string;
    cpu?: number;
    memory?: number;
    env?: string[];
    allowInternetAccess?: boolean;
    networkType?: string;
    nodes?: string[];
    registryUsername?: string;
    registryPassword?: string;
    command?: string[];
    args?: string[];
    dns?: string[];
    allowOut?: string[];
    denyOut?: string[];
    with_cube_ca?: boolean;
    with_cube_ca_env?: boolean;
  }) => api<unknown>('/templates', { method: 'POST', body: JSON.stringify(body) }),
  rebuild: (id: string) =>
    api<unknown>(`/templates/${id}`, { method: 'POST', body: JSON.stringify({}) }),
  getBuildStatus: (id: string, buildID: string) =>
    api<unknown>(`/templates/${id}/builds/${buildID}/status`),
  getBuildLogs: (id: string, buildID: string) =>
    api<{ lines?: string[]; status?: string; progress?: number }>(
      `/templates/${id}/builds/${buildID}/logs`,
    ),
  remove: (id: string) =>
    api<void>(`/templates/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      params: { sync: true },
    }),
  compat: () => api<TemplateCompatMatrix>('/templates/compat'),
  adoptCompatBaseline: (id: string) =>
    api<{ updated: number }>(`/templates/compat/${id}/adopt-baseline`, { method: 'POST' }),
};

export interface SnapshotReplica {
  nodeID?: string | null;
  nodeIP?: string | null;
  phase?: string | null;
  status?: string | null;
  spec?: string | null;
  lastJobID?: string | null;
  lastErrorPhase?: string | null;
  errorMessage?: string | null;
  compatStatus?: string | null;
  compatPolicy?: string | null;
  shimVersion?: string | null;
  agentVersion?: string | null;
  guestImageVersion?: string | null;
  kernelVersion?: string | null;
}

export interface SnapshotSummary {
  // SDK camelCase converter maps snake_case `_id` suffixes to capital `ID`.
  snapshotID: string;
  displayName?: string | null;
  // CubeMaster omits an empty status, so callers must handle undefined.
  status?: string;
  originSandboxID?: string | null;
  originNodeID?: string | null;
  originNodeIP?: string | null;
  instanceType?: string | null;
  version?: string | null;
  createdAt?: string | null;
  rootfsSizeBytesAtSnapshot?: number | null;
  runtimeRefCount?: number | null;
  runtimeRefSandboxes?: string[] | null;
  storageBackend?: string | null;
  replicas?: SnapshotReplica[] | null;
  remoteStatus?: string | null;
  lastError?: string | null;
}

export interface SnapshotListResult {
  items: SnapshotSummary[];
  nextToken: string | null;
}

export const snapshotApi = {
  // next_token is an offset (page N → offset (N-1)*limit); cursor arrives via X-Next-Token.
  list: async (params?: { limit?: number; nextToken?: string }): Promise<SnapshotListResult> => {
    const res = await apiWithHeaders<unknown>('/snapshots', {
      params: {
        limit: params?.limit ?? 100,
        ...(params?.nextToken ? { next_token: params.nextToken } : {}),
      },
    });
    const items = Array.isArray(res.data) ? (res.data as SnapshotSummary[]) : [];
    const nextToken = res.headers.get('x-next-token');
    return { items, nextToken };
  },
  // Detail response wraps the payload: {requestID, snapshot: {...}} (no `data` field).
  get: async (id: string): Promise<SnapshotSummary> => {
    const res = await api<{ snapshot?: SnapshotSummary }>(`/snapshots/${encodeURIComponent(id)}`);
    return res?.snapshot ?? (res as unknown as SnapshotSummary);
  },
  remove: (id: string) => api<void>(`/snapshots/${encodeURIComponent(id)}`, { method: 'DELETE' }),
};

export const versionApi = {
  matrix: () => ops<VersionMatrixDto>('/cluster/versions'),
};

export interface WarehouseComponentSummary {
  name: string;
  versionCount: number;
  arches: string[];
  sizeBytes: number;
  nodesMissing?: number;
}

export interface WarehouseArtifact {
  arch: string;
  sizeBytes: number;
  source: string;
  sourceRef: string;
  checksum: string;
  createdAt: string;
  nodesInstalled?: string[];
  nodesMissing?: string[];
}

export interface WarehouseVersionGroup {
  version: string;
  artifacts: WarehouseArtifact[];
}

export interface WarehouseComponentDetail {
  name: string;
  versions: WarehouseVersionGroup[];
}

export interface WarehouseImportJob {
  id: string;
  source: string;
  sourceRef: string;
  tag: string;
  arch: string;
  status: string;
  error?: string;
  bytesTotal: number;
}

export interface WarehousePreinstallJob {
  id: string;
  nodeId: string;
  arch: string;
  component: string;
  version: string;
  status: string;
  error?: string;
}

export const warehouseApi = {
  listComponents: () => ops<{ components: WarehouseComponentSummary[] }>('/warehouse/components'),
  getComponent: (name: string) =>
    ops<WarehouseComponentDetail>(`/warehouse/components/${encodeURIComponent(name)}`),
  preinstallJobs: (params?: {
    node_id?: string;
    status?: string;
    limit?: number;
    offset?: number;
  }) => ops<{ jobs: WarehousePreinstallJob[]; total: number }>('/warehouse/preinstall', { params }),
  importStatus: (id: string) => ops<WarehouseImportJob>(`/warehouse/imports/${id}`),
  listImports: (params?: { limit?: number; offset?: number }) =>
    ops<{ jobs: WarehouseImportJob[]; total: number }>('/warehouse/imports', { params }),
  createImport: (body: {
    source: 'github' | 'cnb' | 'upload';
    repo?: string;
    tag?: string;
    uploadId?: string;
    arch: string[];
  }) =>
    ops<{ jobs: WarehouseImportJob[] }>('/warehouse/imports', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  preinstall: (body: { nodeIds: string[]; arch: string; component: string; version: string }) =>
    ops<{ jobs: WarehousePreinstallJob[] }>('/warehouse/preinstall', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  deleteVersion: (component: string, version: string, arch: string) =>
    ops<void>(
      `/warehouse/components/${encodeURIComponent(component)}/versions/${encodeURIComponent(version)}`,
      { method: 'DELETE', params: { arch } },
    ),
  upload: (file: File) => {
    const fd = new FormData();
    fd.append('file', file);
    return ops<{ uploadId: string; filename: string }>('/warehouse/uploads', {
      method: 'POST',
      body: fd,
    });
  },
};

export interface QuotaSpecDto {
  // Patch semantics: omit a field to leave it unchanged; an explicit 0/"" resets
  // it to the cubelet default. The API merges absent fields onto the stored spec.
  mcpu_limit?: number;
  mem_limit?: string;
  mvm_limit?: number;
  creation_concurrent_num?: number;
  paused_resource_release_ratio?: number | null;
  expected_revision?: number;
  // Read-only in responses: true = all fields authoritative, false = ratio only.
  node_managed?: boolean;
  revision: number;
  updated_by?: string;
  updated_at?: string;
}

export interface QuotaViewDto {
  node_id: string;
  spec?: QuotaSpecDto;
  actual: {
    milli_cpu: number;
    mem_mb: number;
    max_mvm_num: number;
    create_concurrent_num: number;
  };
  drift: 'none' | 'detected' | 'no_spec' | 'ratio_only';
  // Stored management mode, independent of drift: false = ratio only
  // (adopting requires all four overcommit fields). Absent on older backends.
  node_managed?: boolean;
  effective_paused_ratio?: number;
  paused_ratio_inherited?: boolean;
  message?: string;
}

export interface QuotaHistoryEntryDto {
  operator: string;
  detail: string;
  created_at: string;
}

export interface MachineTypeNode {
  nodeID: string;
  hostIP: string;
  healthy: boolean;
  schedulingDisabled: boolean;
  cpuVendor: string;
  cpuModel: string;
  cpuidHash: string;
  hostKernelRelease: string;
}

export interface MachineTypeCPUIDGroup {
  cpuidHash: string;
  unknown: boolean;
  cpuVendor: string;
  cpuModel: string;
  nodeCount: number;
  nodeIDs: string[];
}

export interface MachineTypeKernelGroup {
  release: string;
  nodeCount: number;
}

export interface MachineTypeView {
  name: string;
  displayName: string;
  description: string;
  createdBy: string;
  updatedBy: string;
  createdAt: string;
  updatedAt: string;
  nodeCount: number;
  healthyNodeCount: number;
  nodes: MachineTypeNode[];
  cpuidGroups: MachineTypeCPUIDGroup[];
  kernelReleases: MachineTypeKernelGroup[];
  warnings: string[];
}

export interface MachineTypeBindResult {
  name: string;
  results: Array<{ nodeID: string; ok: boolean; error?: string }>;
}

export const machineTypeApi = {
  list: () => ops<MachineTypeView[]>('/machine-types'),
  get: (name: string) => ops<MachineTypeView>(`/machine-types/${encodeURIComponent(name)}`),
  create: (body: {
    name: string;
    displayName?: string;
    description?: string;
    nodeIDs?: string[];
  }) => ops<MachineTypeView>('/machine-types', { method: 'POST', body: JSON.stringify(body) }),
  update: (name: string, body: { displayName?: string; description?: string }) =>
    ops<MachineTypeView>(`/machine-types/${encodeURIComponent(name)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  remove: (name: string, unbind: boolean) =>
    ops<void>(`/machine-types/${encodeURIComponent(name)}?unbind=${unbind ? 'true' : 'false'}`, {
      method: 'DELETE',
    }),
  replaceNodes: (name: string, nodeIDs: string[]) =>
    ops<MachineTypeBindResult>(`/machine-types/${encodeURIComponent(name)}/nodes`, {
      method: 'PUT',
      body: JSON.stringify({ nodeIDs }),
    }),
};

export const clusterApi = {
  overview: () => ops<ClusterOverviewDto>('/cluster/overview'),
  nodes: () => ops<ApiNodeView[]>('/nodes').then((items) => items.map(mapNode)),
  node: (id: string) => ops<ApiNodeView>(`/nodes/${id}`).then(mapNode),
  isolate: (id: string, detail?: string) =>
    ops<void>(`/nodes/${id}/isolation`, {
      method: 'PUT',
      body: detail ? JSON.stringify({ detail }) : undefined,
    }),
  unisolate: (id: string, detail?: string) =>
    ops<void>(`/nodes/${id}/isolation`, {
      method: 'DELETE',
      body: detail ? JSON.stringify({ detail }) : undefined,
    }),
  nodeOperations: (id: string) => ops<NodeOperationDto[]>(`/nodes/${id}/operations`),
  // Labels: PATCH merges, PUT replaces the full user-label set, DELETE removes
  // one key. The key travels as a query parameter (keys contain '/').
  setNodeLabel: (id: string, labels: Record<string, string>) =>
    ops<void>(`/nodes/${id}/labels`, { method: 'PATCH', body: JSON.stringify({ labels }) }),
  replaceNodeLabels: (id: string, labels: Record<string, string>) =>
    ops<void>(`/nodes/${id}/labels`, { method: 'PUT', body: JSON.stringify({ labels }) }),
  deleteNodeLabel: (id: string, key: string) =>
    ops<void>(`/nodes/${id}/labels?key=${encodeURIComponent(key)}`, { method: 'DELETE' }),
  setNodeMachineType: (id: string, machineType: string) =>
    ops<void>(`/nodes/${encodeURIComponent(id)}/machine-type`, {
      method: 'PUT',
      body: JSON.stringify({ machineType }),
    }),
  clearNodeMachineType: (id: string) =>
    ops<void>(`/nodes/${encodeURIComponent(id)}/machine-type`, { method: 'DELETE' }),
  // Node disposition / down-node recovery (CubeOps).
  recoverNode: (id: string) =>
    ops<Record<string, unknown>>(`/nodes/${encodeURIComponent(id)}/recovery`, { method: 'POST' }),
  markNodeDown: (id: string) =>
    ops<Record<string, unknown>>(`/nodes/${encodeURIComponent(id)}/down`, { method: 'POST' }),
  destroyNodeSandboxes: (id: string, sandboxIDs: string[]) =>
    ops<Record<string, unknown>>(`/nodes/${encodeURIComponent(id)}/sandboxes/destroy`, {
      method: 'POST',
      body: JSON.stringify({ sandbox_ids: sandboxIDs }),
    }),
  evacuateNode: (
    id: string,
    opts: { confirmNodeID?: string; sandboxIDs?: string[]; dryRun?: boolean } = {},
  ) =>
    ops<Record<string, unknown>>(`/nodes/${encodeURIComponent(id)}/evacuations`, {
      method: 'POST',
      body: JSON.stringify({
        confirm_node_id: opts.confirmNodeID ?? '',
        sandbox_ids: opts.sandboxIDs ?? [],
        dry_run: Boolean(opts.dryRun),
      }),
    }),
  nodeQuota: (id: string) => ops<QuotaViewDto>(`/nodes/${id}/config/quota`),
  setNodeQuota: (id: string, spec: QuotaSpecDto) =>
    ops<{ view: QuotaViewDto; push: { applied: boolean; skip_reason?: string } }>(
      `/nodes/${id}/config/quota`,
      { method: 'PUT', body: JSON.stringify(spec) },
    ),
  nodeQuotaHistory: (id: string) =>
    ops<QuotaHistoryEntryDto[]>(`/nodes/${id}/config/quota/history`),
  config: () =>
    ops<{
      apiEndpoint: string;
      opsApiEndpoint: string;
      sandboxDomain: string;
    }>('/config'),
};

export interface ImageMeta {
  image: string;
  size_bytes: number;
  size_mb: number;
  digest: string | null;
  digest_short: string | null;
}

export interface StoreMeta {
  images: ImageMeta[];
}

export const storeApi = {
  meta: () => ops<StoreMeta>('/store/meta'),
  refresh: () => ops<StoreMeta>('/store/refresh', { method: 'POST' }),
};

export interface AgentInstanceDto {
  id: string;
  name: string;
  status: 'running' | 'starting' | 'stopped' | 'error';
  engine: 'openclaw' | 'hermes';
  env: 'linux' | 'mac';
  model: string;
  version: string;
  bots: Array<'wecom'>;
  botsAvailable: Array<'wecom'>;
  avatar: string;
  avatarTone: 'sky' | 'amber' | 'emerald' | 'rose' | 'violet';
  sandboxId: string;
  templateId: string;
  gatewayUrl: string;
  envUrl: string;
  persistenceMode?: 'full_snapshot' | 'shared_files';
  rootfsSourceType?: 'template' | 'snapshot';
  rootfsSourceId?: string;
  openclawPersistId?: string;
  openclawStatePath?: string;
  wecomConfig?: {
    botId: string;
    botSecret: string;
  };
  setup?: {
    exitCode: number;
    stdout: string;
    stderr: string;
  };
}

export interface AgentWeComConfigDto {
  botId: string;
  botSecret: string;
}

export interface AgentGatewayHealthDto {
  ready: boolean;
}

export interface AgentSetupResultDto {
  exitCode: number;
  stdout: string;
  stderr: string;
}

export interface AgentSnapshotDto {
  snapshotID: string;
  names: string[];
  status?: string;
  snapshotKind?: 'sandbox' | 'agenthub_state';
  originSandboxID?: string;
  publishedTemplateId?: string;
  rootfsSourceType?: 'template' | 'snapshot';
  rootfsSourceId?: string;
  rootfsSnapshotId?: string;
  openclawStateSnapshotPath?: string;
  templateReferenced: boolean;
  isHealthy: boolean;
  parentSnapshotID?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface AgentRollbackResponseDto {
  sandboxID: string;
  snapshotID: string;
  operationID: string;
  status: string;
}

export interface AgentRecoverResponseDto {
  recovered: boolean;
  method: 'restart' | 'rollback';
  snapshotID?: string;
}

export interface AgentPublishTemplateResponseDto {
  templateId: string;
  snapshotId: string;
  name?: string;
}

export interface AgentTemplateDto {
  templateId: string;
  name: string;
  sourceAgentId: string;
  sourceSnapshotId: string;
  sourceSandboxId: string;
  model: string;
  version: string;
  persistenceMode?: 'full_snapshot' | 'shared_files';
  recommended: boolean;
  createdAt?: string;
}

export interface AgentOperationDto {
  operationId: string;
  agentId: string;
  operationType: string;
  status: 'running' | 'succeeded' | 'failed';
  targetId?: string;
  errorMessage?: string;
  createdAt?: string;
  updatedAt?: string;
}

// 存档改为异步：接口立即返回操作 ID，前端轮询操作流水获知完成状态。
export interface AgentSnapshotJobDto {
  operationId: string | null;
  status: string;
}

export interface SessionDto {
  authRequired: boolean;
  authenticated: boolean;
  username?: string;
}

export interface LoginResponseDto {
  accessToken: string;
  refreshToken: string;
  username: string;
  expiresInSecs: number;
}

export const authApi = {
  session: () => ops<SessionDto>('/auth/session'),
  login: (body: { username: string; password: string }) =>
    ops<LoginResponseDto>('/auth/login', { method: 'POST', body: JSON.stringify(body) }).then(
      (resp) => {
        setTokens(resp.accessToken, resp.refreshToken);
        return resp;
      },
    ),
  logout: () => {
    clearTokens();
    return ops<void>('/auth/logout', { method: 'POST' });
  },
  changePassword: (body: { username: string; oldPassword: string; newPassword: string }) =>
    ops<void>('/auth/change-password', { method: 'POST', body: JSON.stringify(body) }),
};

export interface AgentSettingsDto {
  /** Backward-compatible alias for the default LLM API key state. */
  deepseekApiKeyConfigured: boolean;
  /** Backward-compatible masked preview. Never the full key. */
  deepseekApiKeyMasked?: string;
  /** Backward-compatible key source. */
  source: 'database' | 'none';
  /** LLM provider id, e.g. "deepseek" or "custom". */
  llmProvider: string;
  /** OpenAI-compatible base URL. */
  llmBaseUrl: string;
  /** Default model id injected into OpenClaw. */
  llmModel: string;
  /** Whether a usable default LLM API key is available. */
  llmApiKeyConfigured: boolean;
  /** Masked preview of the default LLM API key. Never the full key. */
  llmApiKeyMasked?: string;
  /** Where the LLM API key comes from. */
  llmApiKeySource: 'database' | 'none';
  /** How the LLM credential is delivered to OpenClaw. */
  llmCredentialMode: 'egress' | 'env';
  /** Whether settings can be persisted (requires the AgentHub database). */
  persistenceEnabled: boolean;
  /**
   * Configured gateway domain (e.g. "cube.app"), or undefined when not set.
   * Assistants open their OpenClaw gateway via `<port>-<sandboxId>.<domain>`
   * (subdomain origin) when this is present.
   */
  gatewayDomain?: string;
}

export const agentHubApi = {
  list: () => ops<AgentInstanceDto[]>('/agenthub/instances'),
  listTemplates: () => ops<AgentTemplateDto[]>('/agenthub/templates'),
  registerMarketTemplate: (body: {
    templateId: string;
    name?: string;
    model?: string;
    version?: string;
    recommended?: boolean;
  }) =>
    ops<AgentTemplateDto>('/agenthub/templates/market', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  getSettings: () => ops<AgentSettingsDto>('/agenthub/settings'),
  updateSettings: (body: {
    deepseekApiKey?: string;
    llmProvider?: string;
    llmBaseUrl?: string;
    llmModel?: string;
    llmApiKey?: string;
    llmCredentialMode?: 'egress' | 'env';
    gatewayDomain?: string;
  }) =>
    ops<AgentSettingsDto>('/agenthub/settings', {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
  create: (body: {
    name: string;
    engine: 'openclaw';
    model?: string;
    templateId?: string;
    snapshotId?: string;
    persistenceMode?: 'full_snapshot' | 'shared_files';
    botId?: string;
    botSecret?: string;
  }) =>
    ops<AgentInstanceDto>('/agenthub/instances', {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  delete: (id: string) =>
    ops<void>(`/agenthub/instances/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  restart: (id: string) =>
    ops<AgentSetupResultDto>(`/agenthub/instances/${encodeURIComponent(id)}/restart`, {
      method: 'POST',
    }),
  pause: (id: string) =>
    ops<AgentInstanceDto>(`/agenthub/instances/${encodeURIComponent(id)}/pause`, {
      method: 'POST',
    }),
  resume: (id: string) =>
    ops<AgentInstanceDto>(`/agenthub/instances/${encodeURIComponent(id)}/resume`, {
      method: 'POST',
    }),
  upgrade: (id: string) =>
    ops<AgentSetupResultDto>(`/agenthub/instances/${encodeURIComponent(id)}/upgrade`, {
      method: 'POST',
    }),
  updateModel: (id: string, body: { model: string }) =>
    ops<AgentInstanceDto>(`/agenthub/instances/${encodeURIComponent(id)}/model`, {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
  updateWecomConfig: (id: string, body: { botId: string; botSecret: string }) =>
    ops<AgentInstanceDto>(`/agenthub/instances/${encodeURIComponent(id)}/wecom`, {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
  getWecomConfig: (id: string) =>
    ops<AgentWeComConfigDto | null>(`/agenthub/instances/${encodeURIComponent(id)}/wecom`),
  getGatewayHealth: (id: string) =>
    ops<AgentGatewayHealthDto>(`/agenthub/instances/${encodeURIComponent(id)}/gateway/health`),
  listOperations: (id: string) =>
    ops<AgentOperationDto[]>(`/agenthub/instances/${encodeURIComponent(id)}/operations`),
  listSnapshots: (id: string) =>
    ops<AgentSnapshotDto[]>(`/agenthub/instances/${encodeURIComponent(id)}/snapshots`),
  createSnapshot: (id: string, body: { name?: string }) =>
    ops<AgentSnapshotJobDto>(`/agenthub/instances/${encodeURIComponent(id)}/snapshots`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  deleteSnapshot: (id: string, snapshotId: string) =>
    ops<void>(
      `/agenthub/instances/${encodeURIComponent(id)}/snapshots/${encodeURIComponent(snapshotId)}`,
      {
        method: 'DELETE',
      },
    ),
  updateSnapshot: (id: string, snapshotId: string, body: { name?: string; isHealthy?: boolean }) =>
    ops<void>(
      `/agenthub/instances/${encodeURIComponent(id)}/snapshots/${encodeURIComponent(snapshotId)}`,
      {
        method: 'PATCH',
        body: JSON.stringify(body),
      },
    ),
  recover: (id: string) =>
    ops<AgentRecoverResponseDto>(`/agenthub/instances/${encodeURIComponent(id)}/recover`, {
      method: 'POST',
    }),
  rollback: (id: string, body: { snapshotId: string }) =>
    ops<AgentRollbackResponseDto>(`/agenthub/instances/${encodeURIComponent(id)}/rollback`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  clone: (id: string, body: { name?: string; snapshotId?: string }) =>
    ops<AgentInstanceDto>(`/agenthub/instances/${encodeURIComponent(id)}/clone`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  publishTemplate: (id: string, body: { name?: string; snapshotId?: string }) =>
    ops<AgentPublishTemplateResponseDto>(
      `/agenthub/instances/${encodeURIComponent(id)}/publish-template`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),
  updateTemplate: (templateId: string, body: { name?: string; recommended?: boolean }) =>
    ops<void>(`/agenthub/templates/${encodeURIComponent(templateId)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),
  deleteTemplate: (templateId: string) =>
    ops<void>(`/agenthub/templates/${encodeURIComponent(templateId)}`, {
      method: 'DELETE',
    }),
};
