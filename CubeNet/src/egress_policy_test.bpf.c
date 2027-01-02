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

SEC("tc")
int test_classify_l3_allowed(struct __sk_buff *skb)
{
	struct egress_policy_case tc = {};

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	tc.verdict = classify_l3_allowed(tc.ifindex, tc.daddr, tc.dport,
					 tc.protocol) ? 1 : 0;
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
	__u8 l3_fallback;
	__u8 reserved[1];
};

/* Fixed sandbox identity so restamp can find the L7 ingress entry. */
#define TEST_L7_VM_IP bpf_htonl(0xC0000208) /* 192.0.2.8 */
#define TEST_L7_VM_PORT bpf_htons(40000)

SEC("tc")
int test_session_policy_revoked(struct __sk_buff *skb)
{
	struct session_recheck_case tc = {};
	struct nat_session sess = {};
	struct session_key ikey = {};
	struct ingress_session isess = {};
	struct ingress_session *live;
	__u8 protocol;

	if (bpf_skb_load_bytes(skb, 0, &tc, sizeof(tc)))
		return TC_ACT_SHOT;

	protocol = tc.protocol ? tc.protocol : IPPROTO_TCP;
	sess.packet_class = tc.packet_class;
	sess.l7_scheme = tc.l7_scheme;
	sess.policy_version = tc.sess_policy_version;
	sess.vm_ip = TEST_L7_VM_IP;
	sess.vm_port = TEST_L7_VM_PORT;

	if (tc.packet_class == L7PROXY_PACKET) {
		ikey.src_ip = tc.daddr;
		ikey.dst_ip = TEST_L7_VM_IP;
		ikey.src_port = tc.dport;
		ikey.dst_port = TEST_L7_VM_PORT;
		ikey.version = 0;
		ikey.protocol = protocol;
		isess.version = 1;
		isess.vm_ip = TEST_L7_VM_IP;
		isess.vm_port = TEST_L7_VM_PORT;
		if (bpf_map_update_elem(&ingress_sessions, &ikey, &isess, BPF_ANY))
			return TC_ACT_SHOT;
	}

	tc.revoked = session_policy_revoked(&sess, tc.meta_policy_version,
					    tc.ifindex, tc.daddr, tc.dport,
					    protocol);
	tc.policy_version_out = sess.policy_version;
	if (tc.packet_class == L7PROXY_PACKET) {
		live = bpf_map_lookup_elem(&ingress_sessions, &ikey);
		if (live)
			tc.l3_fallback = live->l3_fallback;
	}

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

	tc.verdict = global_egress_denied(tc.daddr, tc.dport, tc.protocol) ? 1 : 0;
	if (bpf_skb_store_bytes(skb, 0, &tc, sizeof(tc), 0))
		return TC_ACT_SHOT;

	return TC_ACT_OK;
}

char __license[] SEC("license") = "Dual BSD/GPL";
