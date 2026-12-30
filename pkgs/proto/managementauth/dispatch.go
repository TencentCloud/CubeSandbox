// SPDX-License-Identifier: Apache-2.0

package managementauth

// A strict Master gives each Create or Update call a fresh attempt ID.
// Only Cubelet's admission interceptor may acknowledge it as not started.
// The acknowledgement belongs to this RPC, never to a retry or status probe.
const (
	AttemptHeader  = "cube-management-attempt"
	RefusalTrailer = "cube-management-not-started"
)
