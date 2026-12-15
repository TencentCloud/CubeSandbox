// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Cgroup hierarchy version for templates.
//!
//! A version selects the cgroup hierarchy a template and every sandbox created
//! from it boot with. The platform default is the unified (v2) hierarchy;
//! guests that must mount cgroup v1 controllers themselves (Android-based
//! images) select `"v1"`.

use std::fmt;

/// Stable error identifier for the cgroup-version contract.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum CgroupVersionError {
    Invalid(String),
}

impl CgroupVersionError {
    pub fn code(&self) -> &'static str {
        match self {
            Self::Invalid(_) => "cgroup_version_invalid",
        }
    }

    pub fn message(&self) -> String {
        match self {
            Self::Invalid(raw) => format!(
                "{}: invalid cgroupVersion {:?}: supported values are \"v1\" and \"v2\"",
                self.code(),
                raw
            ),
        }
    }
}

impl fmt::Display for CgroupVersionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message())
    }
}

impl std::error::Error for CgroupVersionError {}

/// Translate a client-supplied cgroup version into the value CubeMaster
/// stores on the template request.
///
/// CubeMaster's `normalizeTemplateImageRequest` only knows `""` (the default
/// unified v2 hierarchy) and `"legacy"` (cgroup v1), so the public vocabulary
/// is mapped here, at the API edge, and stored templates are untouched:
///
/// - absent → `None` (omitted, the default unified v2 hierarchy)
/// - `"v2"` → `None` (the default, stated explicitly)
/// - `"v1"` → `Some("legacy")` (cgroup v1, required by Android-based guests)
/// - anything else → [`CgroupVersionError::Invalid`]
///
/// Matching is exact after trimming; a two-value vocabulary gets no case
/// folding. The internal values (`"legacy"`, empty) are not aliases: the
/// field is unreleased, so one vocabulary is enough.
pub fn normalize_request(raw: Option<&str>) -> Result<Option<String>, CgroupVersionError> {
    match raw.map(str::trim) {
        None => Ok(None),
        Some("v2") => Ok(None),
        Some("v1") => Ok(Some("legacy".to_string())),
        Some(other) => Err(CgroupVersionError::Invalid(other.to_string())),
    }
}

/// Map the `cgroup_mode` stored on a template request back to the public
/// vocabulary. Only the legacy selector means v1; every other value, including
/// an absent one, is the platform default.
pub fn from_stored_mode(mode: Option<&str>) -> &'static str {
    match mode.map(str::trim) {
        Some("legacy") => "v1",
        _ => "v2",
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn absent_means_default_unified() {
        assert_eq!(normalize_request(None).unwrap(), None);
    }

    #[test]
    fn v2_is_the_explicit_default() {
        assert_eq!(normalize_request(Some("v2")).unwrap(), None);
        assert_eq!(normalize_request(Some(" v2 ")).unwrap(), None);
    }

    #[test]
    fn v1_maps_to_the_legacy_annotation_after_trim() {
        assert_eq!(
            normalize_request(Some("v1")).unwrap(),
            Some("legacy".to_string())
        );
        assert_eq!(
            normalize_request(Some(" v1 ")).unwrap(),
            Some("legacy".to_string())
        );
    }

    #[test]
    fn internal_vocabulary_is_not_an_alias() {
        for retired in ["legacy", "", "   "] {
            let err = normalize_request(Some(retired)).unwrap_err();
            assert_eq!(err.code(), "cgroup_version_invalid", "{retired:?}");
        }
    }

    #[test]
    fn case_is_not_folded_like_cube_master() {
        let err = normalize_request(Some("V1")).unwrap_err();
        assert_eq!(err.code(), "cgroup_version_invalid");
    }

    #[test]
    fn unknown_values_carry_the_stable_code_and_public_wording() {
        let err = normalize_request(Some("v3")).unwrap_err();
        assert_eq!(err.code(), "cgroup_version_invalid");
        let message = err.message();
        assert!(message.contains("cgroup_version_invalid"), "{message}");
        assert!(
            message
                .contains("invalid cgroupVersion \"v3\": supported values are \"v1\" and \"v2\""),
            "{message}"
        );
    }

    #[test]
    fn stored_mode_maps_back_to_public_values() {
        assert_eq!(from_stored_mode(Some("legacy")), "v1");
        assert_eq!(from_stored_mode(Some(" legacy ")), "v1");
        assert_eq!(from_stored_mode(Some("")), "v2");
        assert_eq!(from_stored_mode(None), "v2");
    }
}
