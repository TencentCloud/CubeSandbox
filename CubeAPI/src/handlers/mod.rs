// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::http::{HeaderMap, HeaderValue};

pub mod health;
pub mod sandboxes;
pub mod snapshots;
pub mod templates;
pub mod volumes;

const S3_DEPRECATION_HEADER_VALUE: &str = "true";
const S3_DEPRECATION_WARNING: &str =
    "299 - \"backend=s3 (CubeS3lvol) is deprecated as of v0.9.0 and scheduled for removal in v1.0.0; migrate to jfs\"";

pub(crate) fn is_deprecated_s3_backend(backend: Option<&str>) -> bool {
    backend
        .map(str::trim)
        .is_some_and(|v| v.eq_ignore_ascii_case("s3"))
}

pub(crate) fn warn_and_attach_s3_deprecation(
    endpoint: &str,
    backend: Option<&str>,
    headers: &mut HeaderMap,
) {
    if !is_deprecated_s3_backend(backend) {
        return;
    }
    tracing::warn!(
        endpoint = endpoint,
        "backend=s3 (CubeS3lvol) is deprecated as of v0.9.0 and scheduled for removal in v1.0.0; migrate to backend=jfs"
    );
    headers.insert(
        "deprecation",
        HeaderValue::from_static(S3_DEPRECATION_HEADER_VALUE),
    );
    headers.insert("warning", HeaderValue::from_static(S3_DEPRECATION_WARNING));
}
