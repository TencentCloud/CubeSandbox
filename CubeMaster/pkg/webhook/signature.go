// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package webhook

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

const (
	// HeaderSignature carries the cryptographic signature for a signed webhook
	// delivery, compatible with E2B's webhook verification header.
	HeaderSignature = "e2b-signature"
	// HeaderSignatureVersion identifies the signing scheme used for
	// HeaderSignature.
	HeaderSignatureVersion = "e2b-signature-version"
	// SignatureVersionV1 is the E2B v1 signature format:
	// base64.RawStdEncoding(SHA-256(secret || rawBody)).
	SignatureVersionV1 = "v1"
)

// SignPayloadV1 computes the E2B v1 signature over the raw JSON request body.
func SignPayloadV1(secret string, rawBody []byte) string {
	h := sha256.New()
	h.Write([]byte(secret))
	h.Write(rawBody)
	return base64.RawStdEncoding.EncodeToString(h.Sum(nil))
}

// VerifySignatureV1 validates an E2B v1 signature in constant time.
func VerifySignatureV1(secret string, rawBody []byte, version, signature string) bool {
	if secret == "" || version != SignatureVersionV1 || signature == "" {
		return false
	}
	expected := SignPayloadV1(secret, rawBody)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) == 1
}
