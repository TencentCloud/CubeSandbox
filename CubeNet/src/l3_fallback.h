// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#ifndef __L3_FALLBACK_H
#define __L3_FALLBACK_H

#include <bpf/bpf_helpers.h>

#include "cubevs.h"

/**
 * classify_l3_allowed - L3 verdict used for CubeEgress fallback
 *
 * Looks up allow_out_v3 at /56 so L7 /58 rows are invisible. A non-expired
 * non-L7 allow hit is L3 allow. Otherwise deny_out, then default allow.
 * L7_REQUIRED hits at /56 are previous-release L7 rows and do not count as
 * an L3 grant.
 *
 * Callers must declare allow_out_v3, deny_out, and mvm_gateway_ip first.
 */
static __always_inline bool classify_l3_allowed(__u32 ifindex, __u32 daddr,
						__u16 dport, __u8 protocol)
{
	struct lpm_key_v3 key = {};
	struct net_policy_value_v3 *value;
	void *inner_map;
	__u64 now = bpf_ktime_get_ns();

	if (daddr == mvm_gateway_ip)
		return true;

	inner_map = bpf_map_lookup_elem(&allow_out_v3, &ifindex);
	if (inner_map) {
		key.prefixlen = L3_PORT_ROW_PREFIXLEN;
		key.ip = daddr;
		key.port = dport;
		key.proto = protocol;
		value = bpf_map_lookup_elem(inner_map, &key);
		if (value && (value->expires_at_ns == 0 ||
			      value->expires_at_ns > now) &&
		    !(value->flags & NET_POLICY_FLAG_L7_REQUIRED))
			return true;
	}

	inner_map = bpf_map_lookup_elem(&deny_out, &ifindex);
	if (inner_map) {
		struct lpm_key deny_key = { .prefixlen = 32, .ip = daddr };
		if (bpf_map_lookup_elem(inner_map, &deny_key))
			return false;
	}

	return true;
}

#endif /* __L3_FALLBACK_H */
