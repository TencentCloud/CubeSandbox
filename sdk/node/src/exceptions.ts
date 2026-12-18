// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

/** Base class for all CubeSandbox SDK errors. */
export class CubeSandboxError extends Error {
  readonly statusCode?: number;
  readonly retCode?: number;

  constructor(message: string, statusCode?: number, retCode?: number) {
    super(message);
    this.name = new.target.name;
    this.statusCode = statusCode;
    this.retCode = retCode;
    Object.setPrototypeOf(this, new.target.prototype);
  }
}

/** Raised when a sandbox is not found (HTTP 404, or a proxy 502). */
export class SandboxNotFoundError extends CubeSandboxError {}

/** Raised when a template is not found (HTTP 404). */
export class TemplateNotFoundError extends CubeSandboxError {}

/** Raised on authentication/authorization failure (HTTP 401/403). */
export class AuthenticationError extends CubeSandboxError {}

/** Raised on an unexpected backend error (HTTP 4xx/5xx). */
export class ApiError extends CubeSandboxError {}

const CONTENT_VOLUME_NOT_FOUND = Symbol("cubesandbox.contentVolumeNotFound");

/** Raised when a volume is not found (HTTP 404). */
export class VolumeNotFoundError extends CubeSandboxError {
  static override [Symbol.hasInstance](instance: unknown): boolean {
    if (Function.prototype[Symbol.hasInstance].call(this, instance)) {
      return true;
    }
    return (
      this === VolumeNotFoundError &&
      typeof instance === "object" &&
      instance !== null &&
      (instance as Record<symbol, unknown>)[CONTENT_VOLUME_NOT_FOUND] === true
    );
  }
}

/** Raised when deleting a volume that is still mounted by one or more sandboxes (HTTP 409). */
export class VolumeInUseError extends CubeSandboxError {}

/** Raised on volume content errors (e2b ``VolumeException``). */
export class VolumeException extends ApiError {}

/**
 * Raised when a path inside a volume is not found (e2b ``VolumePathNotFoundException``).
 * Not a {@link VolumeException}, so catching {@link VolumeException} does not catch a missing path.
 */
export class VolumePathNotFoundException extends CubeSandboxError {}

/**
 * Internal error for a missing volume on a content call: satisfies both
 * ``instanceof VolumePathNotFoundException`` (matching e2b) and
 * ``instanceof VolumeNotFoundError``.
 */
export class ContentVolumeNotFoundError extends VolumePathNotFoundException {
  readonly [CONTENT_VOLUME_NOT_FOUND] = true;
}

/** e2b alias for {@link VolumeNotFoundError}. */
export const VolumeNotFoundException = VolumeNotFoundError;
export type VolumeNotFoundException = VolumeNotFoundError;

/** e2b alias for {@link AuthenticationError}. */
export const AuthenticationException = AuthenticationError;
export type AuthenticationException = AuthenticationError;

/** Raised when a filesystem path is not found. */
export class FilesystemNotFoundError extends CubeSandboxError {}

/**
 * Raised when {@link Filesystem.writeFiles} fails partway through.
 *
 * ``written`` is the number of files successfully written before the failure.
 */
export class PartialWriteError extends CubeSandboxError {
  readonly written: number;

  constructor(message: string, written: number) {
    super(message);
    this.written = written;
  }
}
