// SPDX-License-Identifier: GPL-2.0
/* Copyright (c) 2022 Cube Authors */
#include <vmlinux.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>

#include "cubevs.h"
#include "map.h"
#include "metrics.h"
#include "nat.h"
#include "skb.h"
#include "tcp.h"
#include "tcp_reset.h"

/* Internal Cubelet probe sockets set this mark (see cubevs.h); probes must not
 * refresh sandbox idle activity. Defined here so only localgw embeds it. */
const volatile __u32 cube_probe_mark_mask = 0xFFFF0000u;
const volatile __u32 cube_probe_mark = 0xCE030000u;

/* Update a cube-dev TCP reply before DNAT rewrites the sandbox-assigned
 * destination to mvm_inner_ip.
 *
 * Tracks L7 proxy sessions and node-local identity sessions (SNAT_PACKET
 * delivered via cubegw0, no outer SNAT). A stale session is reset back to the
 * sender and removed. Anything else is non-blocking and returns 0.
 */
static __always_inline int update_l7_session_from_cubedev(struct __sk_buff *skb,
							  __be16 *listen_port)
{
	struct session_key key = {};
	struct nat_session *sess;
	struct ethhdr *l2;
	struct iphdr *l3;
	struct tcphdr *l4;
	__u64 now;

	if (!__pull_headers(skb, &l2, &l3, &l4))
		return 0;
	if (!(l3->frag_off & IP_FRAG_OFF_MASK))
		*listen_port = l4->dest;

	key.src_ip = l3->saddr;
	key.dst_ip = l3->daddr;
	key.src_port = l4->source;
	key.dst_port = l4->dest;
	key.version = 0;
	key.protocol = IPPROTO_TCP;
	sess = lookup_session(&key);
	if (!sess)
		return 0;
	/* Node-local TCP uses an identity tuple and is answered by the host
	 * stack, so the reply also arrives on cube-dev. Without this update the
	 * session stays SYN_SENT and the reaper resets it after 60s.
	 */
	if (sess->packet_class != L7PROXY_PACKET &&
	    !(sess->packet_class == SNAT_PACKET &&
	      sess->node_ifindex == cubegw0_ifindex))
		return 0;

	*listen_port = 0;
	if (session_is_stale(sess)) {
		update_metrics(sess->vm_ip, skb->len, SANDBOX_METRIC_INGRESS,
			      SANDBOX_METRIC_DROP);
		delete_session_pair(&key, sess);
		return tcp_send_reset(skb, skb->ingress_ifindex, l3->saddr);
	}

	now = bpf_ktime_get_ns();
	update_session(IP_CT_DIR_REPLY, sess, now, l4->syn, l4->ack,
		       l4->fin, l4->rst);
	return 0;
}

/* This filter will be attached to the egress path of cube-dev device.
 * It performs a DNAT and then redirect the traffics to Sandbox TAP devices.
 */
SEC("tc")
int from_envoy(struct __sk_buff *skb)
{
	__u32 *ifindex, target, daddr;
	struct mvm_meta *meta = NULL;
	struct mvm_port port = {};
	bool mapped = false;
	struct ethhdr *l2;
	struct iphdr *l3;
	long err;
	int ret;

	if (skb->protocol != bpf_htons(ETH_P_IP))
		return TC_ACT_OK;

	/* A stale (pre-rollback) L7 or node-local session gets its RST reflected
	 * to the sender; stop before delivering the reply to the guest. */
	ret = update_l7_session_from_cubedev(skb, &port.listen_port);
	if (ret)
		return ret;

	ret = pull_headers(skb, &l2, &l3);
	if (ret != TC_ACT_OK)
		return ret;

	daddr = l3->daddr;

	/* NAT and redirect */
	err = dnat(skb, l3, mvm_inner_ip);
	if (err) {
		update_metrics(daddr, skb->len, SANDBOX_METRIC_INGRESS,
			      SANDBOX_METRIC_DROP);
		return TC_ACT_SHOT;
	}

	ret = pull_headers(skb, &l2, &l3);
	if (ret != TC_ACT_OK)
		return ret;

	/* Keep IP_TRANSPARENT proxy replies sourced from the original remote IP.
	 * Only gateway-originated overlay traffic needs to be SNATed to the
	 * sandbox gateway address.
	 */
	if (l3->saddr == cubegw0_ip) {
		err = snat(skb, l3, mvm_gateway_ip);
		if (err) {
			update_metrics(daddr, skb->len, SANDBOX_METRIC_INGRESS,
				      SANDBOX_METRIC_DROP);
			return TC_ACT_SHOT;
		}
	}

	ifindex = bpf_map_lookup_elem(&mvmip_to_ifindex, &daddr);
	if (!ifindex)
		return TC_ACT_SHOT;
	target = *ifindex;
	if (port.listen_port &&
	    !(cube_probe_mark != 0 &&
	      (skb->mark & cube_probe_mark_mask) == cube_probe_mark)) {
		port.ifindex = target;
		meta = bpf_map_lookup_elem(&ifindex_to_mvmmeta, &target);
		/* The reverse mapping can already describe a re-IP'd TAP. */
		if (meta && meta->ip == daddr)
			mapped = bpf_map_lookup_elem(&local_port_mapping, &port) != NULL;
	}

	update_metrics(daddr, skb->len, SANDBOX_METRIC_INGRESS,
		      SANDBOX_METRIC_FORWARDED);
	return redirect_inbound(skb, target, mapped ? meta : NULL);
}

char __license[] SEC("license") = "Dual BSD/GPL";
