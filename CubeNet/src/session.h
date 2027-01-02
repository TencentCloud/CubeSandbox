// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2025 Cube Authors */
#ifndef __SESSION_H
#define __SESSION_H

#include <vmlinux.h>
#include "cubevs.h"
#include "map.h"

enum packet_class {
	SNAT_PACKET = 0,
	L7PROXY_PACKET,
	/* PORT_MAPPING_PACKET marks sessions for statically port-mapped (inbound)
	 * connections. They have no ingress_sessions entry and their key version is
	 * fixed at 0; the rollback generation is carried in nat_session.gen so a
	 * stale (rolled-back) session is found and reset. Only an inbound client
	 * SYN may create a PORT_MAPPING_PACKET session; non-SYN packets without an
	 * active session are rejected/reset. */
	PORT_MAPPING_PACKET,
	/* HAIRPIN_PACKET marks sessions for same-host port-mapping access
	 * (sandbox -> its own node's nodeIP:hostPort). The flow takes the
	 * ordinary SNAT path, but from_cube loops every packet back into the
	 * primary NIC ingress (TCP_HAIRPIN_OK) so from_world can apply the
	 * port-mapping DNAT. Flagged once at session creation: the destination
	 * port's remote_port_mapping entry may churn mid-connection, but the
	 * flow's treatment must not flip with it. */
	HAIRPIN_PACKET,
};

/* Lazy refresh threshold: 1 second in nanoseconds */
#define SESSION_REFRESH_INTERVAL_NS (1000 * 1000 * 1000UL)

/**
 * session_lazy_refresh - refresh session access time if stale
 * @sess:   pointer to the NAT session
 * @now_ns: current monotonic time in nanoseconds
 */
static __always_inline void session_lazy_refresh(struct nat_session *sess, __u64 now_ns)
{
	if (now_ns - sess->access_time > SESSION_REFRESH_INTERVAL_NS)
		sess->access_time = now_ns;
}

/**
 * session_mark_replied - transition simple UNREPLIED -> REPLIED state
 * @dir:             IP_CT_DIR_ORIGINAL or IP_CT_DIR_REPLY
 * @sess:            pointer to the NAT session
 * @unreplied_state: the protocol-specific UNREPLIED state value
 * @replied_state:   the protocol-specific REPLIED state value
 */
static __always_inline void session_mark_replied(enum ip_conntrack_dir dir,
						 struct nat_session *sess,
						 __u8 unreplied_state,
						 __u8 replied_state)
{
	if (dir == IP_CT_DIR_REPLY && sess->state == unreplied_state)
		sess->state = replied_state;
}

/**
 * lookup_session - resolve a reverse-flow key to its egress NAT session
 * @ikey: ingress/reply-direction session key
 *
 * ingress_sessions stores the sandbox identity needed to reconstruct the
 * original-direction egress_sessions key. Both keys use network-byte-order
 * addresses and ports. Returns the live map value, or NULL when either side
 * of the session pair is missing.
 */
static __always_inline struct nat_session *lookup_session(const struct session_key *ikey)
{
	struct ingress_session *isess;
	struct session_key ekey = {};

	isess = bpf_map_lookup_elem(&ingress_sessions, ikey);
	if (!isess)
		return NULL;

	ekey.src_ip = isess->vm_ip;
	ekey.dst_ip = ikey->src_ip;
	ekey.src_port = isess->vm_port;
	ekey.dst_port = ikey->src_port;
	ekey.version = isess->version;
	ekey.protocol = ikey->protocol;

	return bpf_map_lookup_elem(&egress_sessions, &ekey);
}

/* current_gen returns the VM's current rollback generation (mvm_meta->version),
 * or 0 when the metadata is missing. */
static __always_inline __u32 current_gen(__u32 vm_ifindex)
{
	struct mvm_meta *meta = bpf_map_lookup_elem(&ifindex_to_mvmmeta, &vm_ifindex);

	return meta ? meta->version : 0;
}

/* current_gen_by_ip returns the current rollback generation for the sandbox
 * owning vm_ip, resolved via mvmip_to_ifindex. Used when only the VM's IP is
 * available (e.g. an ingress_session value, which has no ifindex). */
static __always_inline __u32 current_gen_by_ip(__be32 vm_ip)
{
	__u32 *ifindex = bpf_map_lookup_elem(&mvmip_to_ifindex, &vm_ip);

	return ifindex ? current_gen(*ifindex) : 0;
}

/* session_is_stale reports whether the session was created in a previous
 * rollback generation: its stamped gen differs from the VM's current version.
 * A sandbox rollback bumps mvm_meta->version, orphaning older sessions. */
static __always_inline bool session_is_stale(const struct nat_session *sess)
{
	return sess->gen != current_gen(sess->vm_ifindex);
}

/* port_mapping_key builds the egress_sessions key for a port_mapping
 * connection. The guest is the server. src_ip is the sandbox-assigned address
 * (mvm_meta->ip), not the shared link-local mvm_inner_ip: every sandbox uses
 * that same inner address, so keying on it would alias distinct sandboxes that
 * listen on the same port and share a peer tuple. Callers must pass the
 * address looked up from ifindex_to_mvmmeta; the packet headers never carry it
 * on the inbound path. Key version stays 0; the rollback generation is carried
 * in the session value's gen field. */
static __always_inline void port_mapping_key(struct session_key *key, __be32 vm_ip,
					     __be32 peer_ip, __be16 peer_port,
					     __be16 listen_port)
{
	key->src_ip = vm_ip;
	key->src_port = listen_port;
	key->dst_ip = peer_ip;
	key->dst_port = peer_port;
	key->version = 0;
	key->protocol = IPPROTO_TCP;
}

/* delete_session_pair removes a stale session's egress entry and its ingress
 * entry (ingress keys use version 0) so the tuple is freed for an immediate
 * reconnect. Only used for SNAT/L7 sessions, which have an ingress entry. */
static __always_inline void delete_session_pair(struct session_key *ikey,
						struct nat_session *sess)
{
	struct session_key ekey = {};

	ekey.src_ip = sess->vm_ip;
	ekey.dst_ip = ikey->src_ip;
	ekey.src_port = sess->vm_port;
	ekey.dst_port = ikey->src_port;
	ekey.version = sess->gen;
	ekey.protocol = ikey->protocol;

	bpf_map_delete_elem(&egress_sessions, &ekey);
	bpf_map_delete_elem(&ingress_sessions, ikey);
}

/* Unified egress policy verdict for a candidate flow.
 *
 * Replaces the former pair l7_scheme_for_flow() (allow_out_v3 /48 L7
 * lookup) and session_policy_allowed() (allow_out_v3 /32 + deny_out /32).
 * Callers classify once and act on the verdict:
 *   FLOW_REJECT  - deny  (drop / RST, never create a session)
 *   FLOW_SNAT   - plain SNAT egress is allowed
 *   FLOW_HTTP   - L7 proxy over HTTP is required
 *   FLOW_HTTPS  - L7 proxy over HTTPS is required
 */
enum flow_verdict {
	FLOW_REJECT = 0,
	FLOW_SNAT,
	FLOW_HTTP,
	FLOW_HTTPS,
};

/**
 * global_egress_denied - platform-level per-packet egress deny check
 * @daddr: destination IP address in network byte order
 * @dport: destination port in network byte order (zero for ICMP)
 * @protocol: IPPROTO_* of the flow
 *
 * Recheck even established flows. Only a miss or explicit SKIP defers
 * to sandbox policy; neither grants access nor bypasses L7.
 */
static __always_inline bool global_egress_denied(__u32 daddr, __u16 dport,
						__u8 protocol)
{
	struct lpm_key_v3 key = {
		.prefixlen = L3_PORT_ROW_PREFIXLEN,
		.ip = daddr,
		.port = dport,
		.proto = protocol,
	};
	__u32 *action = bpf_map_lookup_elem(&global_egress, &key);

	return action && *action != GLOBAL_EGRESS_ACTION_SKIP;
}

/**
 * classify_egress_flow - sandbox policy decision on a global miss or SKIP
 * @ifindex:  TAP ifindex of the originating MVM (policy key)
 * @daddr:    destination IP address in network byte order
 * @dport:    destination port in network byte order (0 for port-agnostic)
 * @protocol: IPPROTO_* of the candidate flow
 *
 * Priority: allow_out_v3 > deny_out > default allow.
 *
 *   1. Look up (daddr, dport, protocol)/58 in allow_out_v3. LPM
 *      automatically falls back to a matching /56 port-scoped row, a
 *      previous-release /56 L7 row, a legacy /48 L7 row, or a /32/subnet
 *      entry. A non-expired L7_REQUIRED entry written as an exact
 *      (ip, port, proto)/58 or /56 row returns FLOW_HTTP / FLOW_HTTPS
 *      whatever the protocol: the row's key already names the protocol it
 *      authorizes (userspace writes L7 rows with proto TCP, so UDP and ICMP
 *      never hit them and fall back to the plain /32 or subnet row, if any).
 *      A legacy (ip, port)/48 L7 row kept from an older release matches every
 *      protocol, so only its TCP goes to L7; UDP and ICMP keep the old
 *      FLOW_SNAT verdict. Any other non-expired allow entry returns
 *      FLOW_SNAT.
 *   2. Else if deny_out matches a /32 (or wider) entry, the flow is
 *      rejected (FLOW_REJECT).
 *   3. Otherwise the flow is allowed via SNAT (default allow).
 *
 * Traffic to mvm_gateway_ip is internal (destined for cube-dev) and always
 * allowed regardless of policy.
 *
 * The L7 (/58) lookup is performed FIRST, before the deny check. DNS-learned
 * L7 entries are stored as (ip, port, TCP)/58 so a later /56 lookup can still
 * recover the L3 verdict for CubeEgress fallback.
 */
static __always_inline __u8 classify_egress_flow(__u32 ifindex, __u32 daddr,
						 __u16 dport, __u8 protocol)
{
	struct lpm_key_v3 key = {};
	struct net_policy_value_v3 *value;
	void *inner_map;
	__u64 now = bpf_ktime_get_ns();

	/* internal traffic destined for the MVM gateway is always allowed */
	if (daddr == mvm_gateway_ip)
		return FLOW_SNAT;

	/* 1) Allow: the /58 lookup resolves an exact L7 (ip, port, proto) rule
	 * or falls back to a /56 port-scoped row, a previous /56 L7 row, a
	 * legacy /48 L7 row, or a plain /32/subnet rule in the same LPM trie.
	 */
	inner_map = bpf_map_lookup_elem(&allow_out_v3, &ifindex);
	if (inner_map) {
		key.prefixlen = L7_ROW_PREFIXLEN;
		key.ip = daddr;
		key.port = dport;
		key.proto = protocol;
		value = bpf_map_lookup_elem(inner_map, &key);
		if (value && (value->expires_at_ns == 0 ||
			      value->expires_at_ns > now)) {
			/* key_prefixlen 58 or 56: an exact (ip, port, proto) L7
			 * row, hit only by the protocol it names. Shorter: a
			 * legacy (ip, port)/48 L7 row, whose L7 intercept is
			 * TCP-only.
			 */
			if ((value->flags & NET_POLICY_FLAG_L7_REQUIRED) &&
			    (value->key_prefixlen == L7_ROW_PREFIXLEN ||
			     value->key_prefixlen == L3_PORT_ROW_PREFIXLEN ||
			     protocol == IPPROTO_TCP)) {
				if (value->scheme == L7_SCHEME_HTTP)
					return FLOW_HTTP;
				if (value->scheme == L7_SCHEME_HTTPS)
					return FLOW_HTTPS;
				/* L7 required but scheme unknown: fail closed rather
				 * than silently downgrading to plain SNAT, which would
				 * bypass the TPROXY intercept the rule asked for. A
				 * well-formed entry always carries a scheme (userspace
				 * populate and DNS-learn both set it), so reaching this
				 * branch means a corrupt or half-written map value.
				 */
				return FLOW_REJECT;
			}
			return FLOW_SNAT;
		}
	}

	/* 2) Deny: /32 (or wider) lookup in deny_out. deny_out inner maps are
	 * keyed by the 8-byte struct lpm_key (see map.h), so use a dedicated key
	 * rather than reusing the 12-byte lpm_key_v3 above — passing a v3 key to
	 * an 8-byte-key map only works because the kernel reads map->key_size
	 * bytes, which is an accident of struct layout, not a contract.
	 */
	inner_map = bpf_map_lookup_elem(&deny_out, &ifindex);
	if (inner_map) {
		struct lpm_key deny_key = { .prefixlen = 32, .ip = daddr };
		if (bpf_map_lookup_elem(inner_map, &deny_key))
			return FLOW_REJECT;
	}

	/* 3) Default: allow via SNAT */
	return FLOW_SNAT;
}

/**
 * classify_l3_allowed - L3 verdict used when CubeEgress falls back
 *
 * Looks up allow_out_v3 at /56 so L7 /58 rows are invisible. A non-expired
 * non-L7 allow hit is L3 allow. Otherwise deny_out, then default allow.
 * L7_REQUIRED hits at /56 are previous-release L7 rows and do not count as
 * an L3 grant.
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

static __always_inline void session_stamp_l3_fallback(struct nat_session *sess,
						     __u32 ifindex, __u32 daddr,
						     __u16 dport, __u8 protocol)
{
	struct session_key ikey = {};
	struct ingress_session *isess;

	if (!sess || sess->packet_class != L7PROXY_PACKET)
		return;

	/* L7 is not SNATed, so the reverse tuple is dest ↔ sandbox. CubeEgress
	 * rebuilds this key from the TPROXY 5-tuple and reads l3_fallback here.
	 */
	ikey.src_ip = daddr;
	ikey.dst_ip = sess->vm_ip;
	ikey.src_port = dport;
	ikey.dst_port = sess->vm_port;
	ikey.version = 0;
	ikey.protocol = protocol;

	isess = bpf_map_lookup_elem(&ingress_sessions, &ikey);
	if (!isess)
		return;
	isess->l3_fallback = classify_l3_allowed(ifindex, daddr, dport, protocol) ?
			     L3_FALLBACK_ALLOW : 0;
}

/**
 * session_verdict - the flow verdict this session was created under
 * @sess: pointer to the NAT session
 *
 * Reconstructed from packet_class + l7_scheme so a re-check can compare the
 * fresh verdict against the cached one. An L7 session with an unknown scheme
 * is a corrupt value; report REJECT so it fails closed, matching
 * classify_egress_flow().
 */
static __always_inline __u8 session_verdict(const struct nat_session *sess)
{
	if (sess->packet_class != L7PROXY_PACKET)
		return FLOW_SNAT;
	if (sess->l7_scheme == L7_SCHEME_HTTP)
		return FLOW_HTTP;
	if (sess->l7_scheme == L7_SCHEME_HTTPS)
		return FLOW_HTTPS;
	return FLOW_REJECT;
}

/**
 * session_policy_revoked - re-evaluate an established flow after a policy update
 * @sess:      pointer to the NAT session
 * @policy_version: policy generation this packet is judged under, read once by
 *                  the caller before any classification
 * @ifindex:   TAP ifindex of the originating MVM
 * @daddr:     destination IP in network byte order
 * @dport:     destination port in network byte order (0 for ICMP)
 * @protocol:  IPPROTO_* passed through to classify_egress_flow
 *
 * Returns true when this flow may no longer carry traffic. Callers retire the
 * session pair with del_session() and reject the packet: TCP answers with an RST
 * like every other unreachable packet here, so the guest fails fast instead of
 * stalling on retransmits; UDP and ICMP have nothing to reset and simply drop.
 *
 * Deleting rather than flagging keeps the retirement self-enforcing. A later
 * non-SYN packet on the same tuple finds no session and is reset, so a revoked
 * flow cannot resume even if a subsequent update re-allows the destination,
 * while a SYN legitimately opens a fresh connection under the current policy.
 *
 * A verdict *change* counts as revocation, not just FLOW_REJECT. Once a flow
 * must switch between plain SNAT and L7 interception there is no way to migrate
 * it -- the two paths disagree on both the reply tuple and who terminates the
 * TCP connection -- so the flow is retired and the client reconnects.
 *
 * Called before update_session(): there is no point advancing the conntrack
 * state of a flow that is about to be deleted.
 *
 * Takes the generation by value rather than re-reading mvm_meta, because
 * userspace can bump it while classify_egress_flow() runs. Re-reading would
 * stamp the flow with a generation newer than the maps it was judged against,
 * and since the stamp is what schedules the next re-check, the flow would never
 * be judged under that generation at all -- silently outliving its revocation.
 * A generation only ever moves forward, so a stale value costs one extra
 * re-check, which is the direction we want to err in.
 */
static __always_inline bool session_policy_revoked(struct nat_session *sess,
						   __u32 policy_version,
						   __u32 ifindex, __u32 daddr,
						   __u16 dport, __u8 protocol)
{
	__u8 verdict;

	if (sess->policy_version == policy_version)
		return false;

	verdict = classify_egress_flow(ifindex, daddr, dport, protocol);
	if (verdict == FLOW_REJECT || verdict != session_verdict(sess))
		return true;
	sess->policy_version = policy_version;
	session_stamp_l3_fallback(sess, ifindex, daddr, dport, protocol);
	return false;
}

/**
 * create_nat_session - create egress session with rollback on failure
 * @skb:           packet skb, used to signal deny reason via skb->cb[]
 * @ekey:          egress session key
 * @now_ns:        current monotonic time
 * @vm_ifindex:    TAP ifindex of the originating MVM
 * @snat_ip:       selected SNAT IP entry
 * @snat_port:     selected SNAT port/identifier in network byte order
 * @initial_state: protocol-specific initial conntrack state
 * @packet_class:  SNAT_PACKET or L7PROXY_PACKET
 * @l7_scheme:     L7_SCHEME_*; NONE for non-L7 sessions
 * @policy_version: generation the caller classified this flow under
 *
 * packet_class and l7_scheme are initialized in the stack value before the
 * single BPF_NOEXIST insertion. This prevents another CPU from observing a
 * partially classified session.
 *
 * Callers must check global policy and, on a miss, sandbox policy before
 * reserving a session.
 *
 * policy_version comes from the caller for the same reason: it has to be the
 * generation read *before* that classification. Reading mvm_meta here would let
 * a concurrent bump stamp the new flow as already judged under a generation it
 * never saw, and the stamp is what schedules its next re-check.
 *
 * Returns true on success, false otherwise (ingress session cleaned up).
 */
static __always_inline bool create_nat_session(struct __sk_buff *skb,
					       struct session_key *ekey,
					       __u64 now_ns, __u32 vm_ifindex,
					       struct snat_ip *snat_ip, __u16 snat_port,
					       __u8 initial_state, __u8 packet_class,
					       __u8 l7_scheme, __u32 policy_version)
{
	struct nat_session sess = {};
	struct session_key ikey = {};
	long err;

	ikey.src_ip = ekey->dst_ip;
	ikey.dst_ip = snat_ip->ip;
	ikey.src_port = ekey->dst_port;
	ikey.dst_port = snat_port;
	ikey.version = 0;
	ikey.protocol = ekey->protocol;

	/* Clear the status word so callers only see a fresh value written by
	 * this invocation. skb->cb[] can carry state from earlier tc filters
	 * in the chain, so we cannot assume it starts at zero.
	 */
	nat_cb_set(skb, NAT_CB_OK);

	sess.access_time = now_ns;
	sess.node_ifindex = snat_ip->ifindex;
	sess.node_ip = snat_ip->ip;
	sess.vm_ifindex = vm_ifindex;
	sess.vm_ip = ekey->src_ip;
	sess.node_port = snat_port;
	sess.vm_port = ekey->src_port;
	sess.state = initial_state;
	sess.packet_class = packet_class;
	sess.l7_scheme = l7_scheme;
	sess.policy_version = policy_version;

	/* Stamp the creation generation (the VM's current mvm_meta->version) so a
	 * reverse-path reader can tell a stale (pre-rollback) session from a
	 * merely reaped one. For SNAT/L7 this equals ekey->version; for
	 * port_mapping the key version is fixed at 0 while gen tracks rollback. */
	{
		struct mvm_meta *meta = bpf_map_lookup_elem(&ifindex_to_mvmmeta, &vm_ifindex);

		if (meta)
			sess.gen = meta->version;
	}
	err = bpf_map_update_elem(&egress_sessions, ekey, &sess, BPF_NOEXIST);
	if (err) {
		/* on failure, clean up the ingress slot we reserved earlier */
		bpf_map_delete_elem(&ingress_sessions, &ikey);
		return false;
	}

	return true;
}

#endif /* __SESSION_H */
