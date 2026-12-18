// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#include <vmlinux.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>

#include "session.h"

struct egress_policy_case {
	__u32 ifindex;
	__u32 daddr;
	__u16 dport;
	__u8 verdict;
	__u8 protocol;
	__u8 reserved[4];
};

SEC("tc")
int test_classify_egress_flow(struct __sk_buff *skb)
{
	struct egress_policy_case tc = {};

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	tc.verdict = classify_egress_flow(tc.ifindex, tc.daddr, tc.dport,
					  tc.protocol);
	if (bpf_skb_store_bytes(skb, 0, &tc, sizeof(tc), 0))
		return TC_ACT_SHOT;

	return TC_ACT_OK;
}

/* Mirrors sessionRecheckCase in egress_policy_test.go. */
struct session_recheck_case {
	__u32 ifindex;
	__u32 daddr;
	__u32 sess_policy_version;
	__u32 meta_policy_version;
	__u32 policy_version_out;
	__u16 dport;
	__u8 packet_class;
	__u8 l7_scheme;
	__u8 revoked;
	__u8 protocol;
	__u8 sess_global_allowed;
	__u8 global_allowed;
};

SEC("tc")
int test_session_policy_revoked(struct __sk_buff *skb)
{
	struct session_recheck_case tc = {};
	struct nat_session sess = {};

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	sess.packet_class = tc.packet_class;
	sess.l7_scheme = tc.l7_scheme;
	sess.policy_version = tc.sess_policy_version;
	sess.global_allowed = tc.sess_global_allowed;

	tc.revoked = session_policy_revoked(&sess, tc.meta_policy_version,
					    tc.global_allowed, tc.ifindex, tc.daddr, tc.dport,
					    tc.protocol ? tc.protocol : IPPROTO_TCP);
	tc.policy_version_out = sess.policy_version;
	tc.sess_global_allowed = sess.global_allowed;

	if (bpf_skb_store_bytes(skb, 0, &tc, sizeof(tc), 0))
		return TC_ACT_SHOT;

	return TC_ACT_OK;
}

SEC("tc")
int test_global_egress_denied(struct __sk_buff *skb)
{
	struct egress_policy_case tc = {};

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	tc.verdict = global_egress_denied(tc.daddr, tc.dport, tc.protocol, NULL) ? 1 : 0;
	if (bpf_skb_store_bytes(skb, 0, &tc, sizeof(tc), 0))
		return TC_ACT_SHOT;

	return TC_ACT_OK;
}

char __license[] SEC("license") = "Dual BSD/GPL";
