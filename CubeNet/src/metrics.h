// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright (c) 2026 Cube Authors */
#ifndef __METRICS_H
#define __METRICS_H

#include "map.h"

static __always_inline void update_metrics(__u32 sandbox_ip, __u64 bytes,
					   __u32 direction, __u32 reason)
{
	struct sandbox_metrics *value;
	bool ingress = direction == SANDBOX_METRIC_INGRESS;

	value = bpf_map_lookup_elem(&sandbox_metrics, &sandbox_ip);
	if (!value)
		return;

	switch (reason) {
	case SANDBOX_METRIC_FORWARDED:
		if (ingress) {
			__sync_fetch_and_add(&value->ingress_packets, 1);
			__sync_fetch_and_add(&value->ingress_bytes, bytes);
		} else {
			__sync_fetch_and_add(&value->egress_packets, 1);
			__sync_fetch_and_add(&value->egress_bytes, bytes);
		}
		break;
	case SANDBOX_METRIC_DROP:
		if (ingress) {
			__sync_fetch_and_add(&value->ingress_drop_packets, 1);
			__sync_fetch_and_add(&value->ingress_drop_bytes, bytes);
		} else {
			__sync_fetch_and_add(&value->egress_drop_packets, 1);
			__sync_fetch_and_add(&value->egress_drop_bytes, bytes);
		}
		break;
	case SANDBOX_METRIC_SNAT_ALLOC_FAIL:
		__sync_fetch_and_add(&value->snat_alloc_failures, 1);
		break;
	default:
		return;
	}
}

static __always_inline int redirect_inbound(struct __sk_buff *skb, __u32 ifindex,
					   bool observe)
{
	struct activity_sample *sample;
	bool notify = false;
	__u64 now;
	int ret = bpf_redirect(ifindex, 0);

	if (ret != TC_ACT_REDIRECT || !observe)
		return ret;
	sample = bpf_map_lookup_elem(&tap_activity, &ifindex);
	if (!sample)
		return ret;
	now = bpf_ktime_get_ns();
	bpf_spin_lock(&sample->lock);
	if (now > sample->last_ns) {
		sample->last_ns = now;
		if (!sample->notified_ns || now - sample->notified_ns >= NSEC_PER_SEC) {
			sample->notified_ns = now;
			notify = true;
		}
	}
	bpf_spin_unlock(&sample->lock);
	if (notify) {
		struct {
			__u64 at_ns;
			__u32 ifindex, version;
		} event = {now, ifindex, 2};
		bpf_perf_event_output(skb, &activity_events, BPF_F_CURRENT_CPU,
				      &event, sizeof(event));
	}
	return ret;
}

#endif /* __METRICS_H */
