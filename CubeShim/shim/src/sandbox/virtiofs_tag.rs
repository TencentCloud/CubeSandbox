// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use sha2::{Digest, Sha256};

/// virtio spec 1.2, 5.11.4: the tag field is 36 bytes.
pub(crate) const VIRTIOFS_TAG_MAX_LEN: usize = 36;

/// One path segment. `.` and `..` would escape `/run/virtiofs`.
pub(crate) fn valid_virtiofs_tag(tag: &str) -> bool {
    !tag.is_empty()
        && tag.len() <= VIRTIOFS_TAG_MAX_LEN
        && !tag.contains('\0')
        && !tag.contains('/')
        && !tag.chars().any(char::is_whitespace)
        && tag != "."
        && tag != ".."
}

/// Tag stored on the virtiofs device.
///
/// A name that already fits is kept. A longer volume id is replaced with
/// `v` plus the first 32 hex characters of its SHA-256, which is 33 bytes.
/// The same input always produces the same tag. This must match Cubelet
/// `virtiofsDeviceTag` and the agent copy of this function.
pub(crate) fn resolve_virtiofs_tag(id: &str) -> Result<String, String> {
    if id.len() <= VIRTIOFS_TAG_MAX_LEN {
        if valid_virtiofs_tag(id) {
            return Ok(id.to_string());
        }
        return Err(format!("invalid virtiofs tag {:?}", id));
    }
    let digest = Sha256::digest(id.as_bytes());
    let mut hex = String::with_capacity(32);
    for byte in digest.iter().take(16) {
        hex.push_str(&format!("{:02x}", byte));
    }
    Ok(format!("v{}", hex))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolve_virtiofs_tag_keeps_a_short_name_and_hashes_a_long_one() {
        assert_eq!(resolve_virtiofs_tag("hostdir-0").unwrap(), "hostdir-0");
        let uuid = "123e4567-e89b-12d3-a456-426614174000";
        assert_eq!(uuid.len(), 36);
        assert_eq!(resolve_virtiofs_tag(uuid).unwrap(), uuid);

        let long = "a".repeat(37);
        let tag = resolve_virtiofs_tag(&long).unwrap();
        assert_eq!(tag, "v21ec055b38ce759cd4d0f477e9bdec2c");
        assert!(tag.len() <= VIRTIOFS_TAG_MAX_LEN);
        assert_eq!(resolve_virtiofs_tag(&tag).unwrap(), tag);

        assert!(resolve_virtiofs_tag("a/b").is_err());
        assert!(resolve_virtiofs_tag(".").is_err());
        assert!(resolve_virtiofs_tag("vol 1").is_err());
    }
}
