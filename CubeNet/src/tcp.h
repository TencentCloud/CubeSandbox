// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2023 Cube Authors */
#ifndef __TCP_H
#define __TCP_H

#include <vmlinux.h>
#include "cubevs.h"
#include "session.h"

#define TCP_CONNTRACK_SYN_SENT2	TCP_CONNTRACK_LISTEN

#define sNO TCP_CONNTRACK_NONE
#define sSS TCP_CONNTRACK_SYN_SENT
#define sSR TCP_CONNTRACK_SYN_RECV
#define sES TCP_CONNTRACK_ESTABLISHED
#define sFW TCP_CONNTRACK_FIN_WAIT
#define sCW TCP_CONNTRACK_CLOSE_WAIT
#define sLA TCP_CONNTRACK_LAST_ACK
#define sTW TCP_CONNTRACK_TIME_WAIT
#define sCL TCP_CONNTRACK_CLOSE
#define sS2 TCP_CONNTRACK_SYN_SENT2
#define sIV TCP_CONNTRACK_MAX
#define sIG TCP_CONNTRACK_IGNORE

/*
 * The TCP state transition table needs a few words...
 *
 * We are the man in the middle. All the packets go through us
 * but might get lost in transit to the destination.
 * It is assumed that the destinations can't receive segments
 * we haven't seen.
 *
 * The checked segment is in window, but our windows are *not*
 * equivalent with the ones of the sender/receiver. We always
 * try to guess the state of the current sender.
 *
 * The meaning of the states are:
 *
 * NONE:	initial state
 * SYN_SENT:	SYN-only packet seen
 * SYN_SENT2:	SYN-only packet seen from reply dir, simultaneous open
 * SYN_RECV:	SYN-ACK packet seen
 * ESTABLISHED:	ACK packet seen
 * FIN_WAIT:	FIN packet seen
 * CLOSE_WAIT:	ACK seen (after FIN)
 * LAST_ACK:	FIN seen (after FIN)
 * TIME_WAIT:	last ACK seen
 * CLOSE:	closed connection (RST)
 *
 * Packets marked as IGNORED (sIG):
 *	if they may be either invalid or valid
 *	and the receiver may send back a connection
 *	closing RST or a SYN/ACK.
 *
 * Packets marked as INVALID (sIV):
 *	if we regard them as truly invalid packets
 */
/* Each row has ten four-bit states, so it fits in a single immediate.
 * Select rows with branches rather than an indexed array or dense switch:
 * clang must not turn the selection back into a .rodata lookup table.
 */
_Static_assert(TCP_CONNTRACK_MAX == 10 &&
	       TCP_CONNTRACK_SYN_SENT2 == 9 &&
	       TCP_CONNTRACK_IGNORE <= 0xf,
	       "TCP conntrack rows must fit in a 64-bit word");

#define TCP_CT_ROW(s0, s1, s2, s3, s4, s5, s6, s7, s8, s9) ( \
	((__u64)(s0) << 0)  | ((__u64)(s1) << 4)  | ((__u64)(s2) << 8)  | \
	((__u64)(s3) << 12) | ((__u64)(s4) << 16) | ((__u64)(s5) << 20) | \
	((__u64)(s6) << 24) | ((__u64)(s7) << 28) | ((__u64)(s8) << 32) | \
	((__u64)(s9) << 36))

static __always_inline __u64 get_conntrack_row(enum ip_conntrack_dir dir,
					     bool syn, bool ack, bool fin, bool rst)
{
	/* Preserve flag precedence: RST, SYN (with or without ACK), FIN, ACK. */
	if (rst)
		return TCP_CT_ROW(sIV, sCL, sCL, sCL, sCL, sCL, sCL, sCL, sCL, sCL);
	if (syn) {
		if (dir == IP_CT_DIR_ORIGINAL)
			return ack ? TCP_CT_ROW(sIV, sIV, sSR, sIV, sIV, sIV, sIV, sIV, sIV, sSR)
				   : TCP_CT_ROW(sSS, sSS, sIG, sIG, sIG, sIG, sIG, sSS, sSS, sS2);
		return ack ? TCP_CT_ROW(sIV, sSR, sIG, sIG, sIG, sIG, sIG, sIG, sIG, sSR)
			   : TCP_CT_ROW(sIV, sS2, sIV, sIV, sIV, sIV, sIV, sSS, sIV, sS2);
	}
	if (fin)
		return TCP_CT_ROW(sIV, sIV, sFW, sFW, sLA, sLA, sLA, sTW, sCL, sIV);
	if (ack) {
		if (dir == IP_CT_DIR_ORIGINAL)
			return TCP_CT_ROW(sES, sIV, sES, sES, sCW, sCW, sTW, sTW, sCL, sIV);
		return TCP_CT_ROW(sIV, sIG, sSR, sES, sCW, sCW, sTW, sTW, sCL, sIG);
	}
	/* No relevant flags: all transitions are invalid. Zero is a sentinel,
	 * not a packed row of TCP_CONNTRACK_NONE transitions.
	 */
	return 0;
}

static __always_inline long snat_tcp(struct __sk_buff *skb,
				     __u32 ifindex, struct ethhdr *l2, struct iphdr *l3, struct tcphdr *l4,
				     __u16 listen_port, __u16 host_port)
{
	__u32 saddr, offset, node_ip = nodenic_ip;
	union macaddr *macaddr;
	__u16 ip_hlen;
	__u64 flags;
	long err;

	saddr = l3->saddr;
	node_ip = nodenic_ip;
	ip_hlen = BPF_CORE_READ_BITFIELD(l3, ihl);
	ip_hlen <<= 2;

	/* Update L2 addrs */
	macaddr = (union macaddr *)l2->h_dest;
	macaddr->p1 = nodegw_macaddr_p1;
	macaddr->p2 = nodegw_macaddr_p2;
	macaddr = (union macaddr *)l2->h_source;
	macaddr->p1 = nodenic_macaddr_p1;
	macaddr->p2 = nodenic_macaddr_p2;

	/* Update L4 csum and source port */
	offset = TCP_CSUM_OFF(ip_hlen);
	flags = BPF_F_PSEUDO_HDR | sizeof(saddr);
	err = bpf_l4_csum_replace(skb, offset, saddr, node_ip, flags);
	if (err)
		return err;

	/* update TCP csum for port change (not part of pseudo-header) */
	flags = sizeof(listen_port);
	err = bpf_l4_csum_replace(skb, offset, listen_port, host_port, flags);
	if (err)
		return err;

	flags = 0;
	err = bpf_skb_store_bytes(skb, TCP_SRC_OFF(ip_hlen), &host_port, sizeof(host_port), flags);
	if (err)
		return err;

	/* Update L3 csum and source addr */
	err = bpf_l3_csum_replace(skb, IP_CSUM_OFF, saddr, node_ip, sizeof(saddr));
	if (err)
		return err;

	flags = 0;
	err = bpf_skb_store_bytes(skb, IP_SADDR_OFF, &node_ip, sizeof(node_ip), flags);
	if (err)
		return err;

	return 0;
}

static __always_inline void update_session(enum ip_conntrack_dir dir, struct nat_session *sess,
					   __u64 now_ns, bool syn, bool ack, bool fin, bool rst)
{
	__u8 old_state, new_state;
	__u64 row;

	session_lazy_refresh(sess, now_ns);

	/* update CT state */
	if (dir > IP_CT_DIR_REPLY) {
		/* dir should be either IP_CT_DIR_ORIGINAL or IP_CT_DIR_REPLY */
		return;
	}

	old_state = sess->state;
	if (old_state > TCP_CONNTRACK_SYN_SENT2) {
		/* Bound the shift below and reject invalid stored states. */
		return;
	}

	row = get_conntrack_row(dir, syn, ack, fin, rst);
	if (!row)
		return;
	new_state = (row >> (old_state << 2)) & 0xf;
	if (new_state > TCP_CONNTRACK_SYN_SENT2) {
		/* TCP_CONNTRACK_SYN_SENT2 = TCP_CONNTRACK_LISTEN = 9
		 * If we reach here, the state should be either
		 *   - sIG (IGNORED)
		 *   - sIV (INVALID)
		 * Proceed with state intact
		 */
		return;
	}

	if (!rst && !syn && fin) {
		/* A retransmitted FIN from the side that initiated close must not be
		 * mistaken for the peer's FIN. The generic conntrack table cannot
		 * distinguish direction once it reaches FIN_WAIT/CLOSE_WAIT, so use
		 * active_close to retain the state until the opposite side sends FIN.
		 */
		if ((old_state == TCP_CONNTRACK_FIN_WAIT ||
		     old_state == TCP_CONNTRACK_CLOSE_WAIT) &&
		    ((sess->active_close && dir == IP_CT_DIR_ORIGINAL) ||
		     (!sess->active_close && dir == IP_CT_DIR_REPLY)))
			new_state = old_state;

		/* Record only a real original-direction transition that initiates
		 * close. Checking the classified packet and computed transition avoids
		 * marking RST|FIN or SYN|FIN packets as active closes. If reply sent
		 * FIN first, the state is already FIN_WAIT/CLOSE_WAIT when original
		 * later sends FIN and active_close remains zero.
		 */
		if (dir == IP_CT_DIR_ORIGINAL &&
		    new_state == TCP_CONNTRACK_FIN_WAIT &&
		    new_state != old_state)
			sess->active_close = 1;
	}

	/* no store if state remain unchanged */
	if (new_state != old_state) {
		sess->state = new_state;
		if (new_state == TCP_CONNTRACK_SYN_SENT || new_state == TCP_CONNTRACK_SYN_RECV)
			sess->active_close = 0;
	}
}

static __always_inline bool create_new_sessions(struct __sk_buff *skb,
						struct session_key *ekey,
						__u64 now_ns, __u32 vm_ifindex,
						struct snat_ip *snat_ip, __u16 snat_port,
						__u8 packet_class, __u8 l7_scheme,
						__u32 policy_version, bool global_allowed)
{
	return create_nat_session(skb, ekey, now_ns, vm_ifindex, snat_ip, snat_port,
				  TCP_CONNTRACK_SYN_SENT, packet_class, l7_scheme,
				  policy_version, global_allowed);
}

#endif /* __TCP_H */
