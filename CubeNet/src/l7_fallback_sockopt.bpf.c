// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#include <vmlinux.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>

#include "cubevs.h"

#ifndef AF_INET
#define AF_INET 2
#endif
#ifndef SOL_SOCKET
#define SOL_SOCKET 1
#endif
#ifndef SO_MARK
#define SO_MARK 36
#endif
#ifndef IPPROTO_TCP
#define IPPROTO_TCP 6
#endif

#define CUBEVS_L3_MAPS_UNPINNED
#include "l3_fallback_maps.h"

CUBEVS_MAP_MVMIP_TO_IFINDEX;
CUBEVS_MAP_INGRESS_SESSIONS;
CUBEVS_MAP_ALLOW_OUT_V3;
CUBEVS_MAP_DENY_OUT;

#include "l3_fallback.h"

static __always_inline int write_mark(struct bpf_sockopt *ctx, int mark)
{
	__u8 *optval = ctx->optval;
	__u8 *optval_end = ctx->optval_end;

	if (ctx->optlen < (int)sizeof(mark))
		return 1;
	if (optval + sizeof(mark) > optval_end)
		return 1;
	*(int *)optval = mark;
	/* GETSOCKOPT runs after the kernel handler. Successful SO_MARK
	 * already returns a 4-byte optval and retval 0, so only the
	 * payload needs to be overwritten.
	 */
	return 1;
}

SEC("cgroup/getsockopt")
int cube_l3_fallback_getsockopt(struct bpf_sockopt *ctx)
{
	struct bpf_sock *sk;
	struct session_key ikey = {};
	__u32 *ifindex;
	__u32 daddr;
	__u32 sandbox_ip;
	__u16 dport;
	__u16 sandbox_port;

	if (ctx->level != SOL_SOCKET || ctx->optname != SO_MARK)
		return 1;

	sk = ctx->sk;
	if (!sk || sk->family != AF_INET || sk->protocol != IPPROTO_TCP)
		return write_mark(ctx, 0);

	/* TPROXY accept socket: local is the original destination, remote is
	 * the sandbox. classify_l3_allowed() wants destination IP/port in the
	 * same byte order CubeVS uses on the wire.
	 */
	daddr = sk->src_ip4;
	sandbox_ip = sk->dst_ip4;
	dport = bpf_htons((__u16)sk->src_port);
	sandbox_port = sk->dst_port;

	ikey.src_ip = daddr;
	ikey.dst_ip = sandbox_ip;
	ikey.src_port = dport;
	ikey.dst_port = sandbox_port;
	ikey.version = 0;
	ikey.protocol = IPPROTO_TCP;
	if (!bpf_map_lookup_elem(&ingress_sessions, &ikey))
		return write_mark(ctx, 0);

	ifindex = bpf_map_lookup_elem(&mvmip_to_ifindex, &sandbox_ip);
	if (!ifindex)
		return write_mark(ctx, 0);

	return write_mark(ctx, classify_l3_allowed(*ifindex, daddr, dport,
						   IPPROTO_TCP) ?
			  L3_FALLBACK_ALLOW_MARK : 0);
}

char LICENSE[] SEC("license") = "GPL";
