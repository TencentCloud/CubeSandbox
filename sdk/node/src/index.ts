// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

export const VERSION = "0.9.1";

export {
  Sandbox,
  JUPYTER_PORT,
  MCP_PORT,
  type McpServer,
  type GitHubMcpServerConfig,
  type CreateOptions,
  type RunCodeOptions,
  type PauseOptions,
  type WaitPauseRemoteReadyOptions,
  type ListSnapshotsOptions,
  type WaitSnapshotRemoteReadyOptions,
  type CreateSnapshotOptions,
  type NetworkOptions,
  type UpdateNetworkOptions,
  type LifecycleOptions,
} from "./sandbox.js";

export { Config, resolveConfig, NEVER_TIMEOUT, type ConfigOptions } from "./config.js";

export {
  Execution,
  Result,
  Logs,
  ExecutionError,
  OutputMessage,
  SnapshotInfo,
} from "./models.js";

export {
  CubeSandboxError,
  SandboxNotFoundError,
  TemplateNotFoundError,
  AuthenticationError,
  AuthenticationException,
  ApiError,
  FilesystemNotFoundError,
  PartialWriteError,
  VolumeNotFoundError,
  VolumeNotFoundException,
  VolumeInUseError,
  VolumeException,
  VolumePathNotFoundException,
} from "./exceptions.js";

export {
  Volume,
  VolumeInfo,
  VolumeFileType,
  VolumeMount,
  MAX_VOLUME_NAME_LEN,
  MAX_VOLUME_PRIVATE_DATA_LEN,
  type VolumeEntryStat,
  type VolumeContentOptions,
  type VolumeListOptions,
  type VolumeReadFileOptions,
  type VolumeMountsArg,
} from "./volume.js";

export {
  Commands,
  CommandHandle,
  ENVD_PORT,
  DEFAULT_ENVD_USER,
  type CommandResult,
  type CommandOutput,
  type CommandOptions,
  type CommandConnectOptions,
  type CommandWaitOptions,
  type ProcessInfo,
} from "./commands.js";

export {
  Filesystem,
  Watcher,
  type FileEntry,
  type WriteEntry,
  type WatchEvent,
} from "./filesystem.js";

export {
  Pty,
  PtyHandle,
  type PtySize,
  type PtyOutput,
  type PtyCreateOptions,
  type PtyConnectOptions,
} from "./pty.js";

export {
  Template,
  TemplateInfo,
  TemplateBuild,
  type TemplateBuildOptions,
} from "./template.js";

export {
  type Rule,
  type Match,
  type Action,
  type Inject,
  type Scheme,
  type Method,
  type AuditLevel,
  type NetworkRules,
  type E2BPerHostRules,
  type E2BTransformEntry,
} from "./policy.js";

export { type RunCodeCallbacks } from "./stream.js";
