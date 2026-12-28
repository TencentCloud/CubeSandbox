// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#ifndef __L3_FALLBACK_MAPS_H
#define __L3_FALLBACK_MAPS_H

#include "cubevs.h"

/* CubeVS pins these maps by name. The GETSOCKOPT object defines
 * CUBEVS_L3_MAPS_UNPINNED and reuses the live pins through MapReplacements,
 * so an upgrade keeps the existing tables instead of creating a second copy.
 */
#ifdef CUBEVS_L3_MAPS_UNPINNED
#define CUBEVS_L3_MAP_PINNING
#else
#define CUBEVS_L3_MAP_PINNING __uint(pinning, LIBBPF_PIN_BY_NAME);
#endif

/* MVM IP to ifindex (managed by upper layer)
 *
 * key:   IP address in network byte order assigned to MVM
 * value: ifindex of the TAP device assigned to MVM
 */
#define CUBEVS_MAP_MVMIP_TO_IFINDEX					\
struct {								\
	__uint(type, BPF_MAP_TYPE_HASH);				\
	__uint(max_entries, MAX_ENTRIES);				\
	__type(key, __u32);						\
	__type(value, __u32);						\
	CUBEVS_L3_MAP_PINNING						\
} mvmip_to_ifindex SEC(".maps")

/* Ingress session table
 *
 * key:   5-tuple for ingress packet
 * value: used to construct lookup key for egress_sessions.
 */
#define CUBEVS_MAP_INGRESS_SESSIONS					\
struct {								\
	__uint(type, BPF_MAP_TYPE_HASH);				\
	__uint(max_entries, MAX_SESSIONS);				\
	__type(key, struct session_key);				\
	__type(value, struct ingress_session);				\
	CUBEVS_L3_MAP_PINNING						\
} ingress_sessions SEC(".maps")

/* Egress allow list v3 (hash of maps)
 *
 * key:   ifindex of the TAP device
 * value: fd of inner LPM trie map (destination ip[:port] allow list)
 *
 * Inner keys use lpm_key_v3 so a single longest-prefix lookup resolves
 * exact L7 (ip, port, proto) (prefixlen 58), port-scoped (ip, port, proto)
 * (prefixlen 56), legacy exact (ip, port) (prefixlen 48),
 * ip-only / any-port (prefixlen 32), or ip/mask subnet (prefixlen < 32)
 * rules. Inner values use
 * net_policy_value_v3, which marks the L7 scheme directly (the port is
 * now part of the key, so no per-packet (port, scheme) array scan).
 * A zero expires_at_ns means a static entry; a non-zero expires_at_ns
 * means a temporary DNS-learned entry.
 */
#define CUBEVS_MAP_ALLOW_OUT_V3						\
struct {								\
	__uint(type, BPF_MAP_TYPE_HASH_OF_MAPS);			\
	__uint(max_entries, MAX_ENTRIES);				\
	__type(key, __u32);						\
	CUBEVS_L3_MAP_PINNING						\
	__array(values, struct {					\
		__uint(type, BPF_MAP_TYPE_LPM_TRIE);			\
		__uint(max_entries, MAX_IP_RULE_ENTRIES);		\
		__type(key, struct lpm_key_v3);				\
		__type(value, struct net_policy_value_v3);		\
		__uint(map_flags, BPF_F_NO_PREALLOC);			\
	});								\
} allow_out_v3 SEC(".maps")

/* Egress deny list (hash of maps)
 *
 * key:   ifindex of the TAP device
 * value: fd of inner LPM trie map (destination IP deny list)
 *
 * If the inner map exists for a given ifindex and the destination IP
 * matches an entry, the packet is denied.
 */
#define CUBEVS_MAP_DENY_OUT						\
struct {								\
	__uint(type, BPF_MAP_TYPE_HASH_OF_MAPS);			\
	__uint(max_entries, MAX_ENTRIES);				\
	__type(key, __u32);						\
	CUBEVS_L3_MAP_PINNING						\
	__array(values, struct {					\
		__uint(type, BPF_MAP_TYPE_LPM_TRIE);			\
		__uint(max_entries, MAX_IP_RULE_ENTRIES);		\
		__type(key, struct lpm_key);				\
		__type(value, __u32);					\
		__uint(map_flags, BPF_F_NO_PREALLOC);			\
	});								\
} deny_out SEC(".maps")

#endif /* __L3_FALLBACK_MAPS_H */
