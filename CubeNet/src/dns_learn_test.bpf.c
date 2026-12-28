// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#include <vmlinux.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>

#include "dns_query.h"

struct dns_learn_case {
	__u32 ifindex;
	__u32 daddr;
	__u8 allowed;
	__u8 reserved[7];
};

SEC("tc")
int test_dns_learn_query_allowed(struct __sk_buff *skb)
{
	struct dns_learn_case tc = {};

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	tc.allowed = dns_learn_query_allowed(tc.ifindex, tc.daddr) ? 1 : 0;
	if (bpf_skb_store_bytes(skb, 0, &tc, sizeof(tc), 0))
		return TC_ACT_SHOT;

	return TC_ACT_OK;
}

char __license[] SEC("license") = "Dual BSD/GPL";
