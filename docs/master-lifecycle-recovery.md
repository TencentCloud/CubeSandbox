# Recovering sandbox lifecycle operations

A missing worker route does not prove that a sandbox has stopped. The create-time
host stored in the canonical specification may be stale after a cross-node
resume, so it is not used as fallback authorization for a destroy request.

When a sandbox still has a durable specification but no current route, destroy
preserves the specification and references. Asynchronous delete returns
`CubeletUnHealthy` (130408) before enqueueing; synchronous delete retains its
`MasterInternalError` (130593) response with an unavailable-route message.
Restore the owning worker's registration or reconcile its current routing record,
then retry deletion with the full sandbox ID. A missing or unavailable explicit
HostID also reports worker unavailability rather than claiming the sandbox is
absent.

A successful asynchronous delete response acknowledges enqueueing, not physical
VM destruction or reference cleanup. Use synchronous deletion when the caller
needs that result. Failed reference release retains the canonical specification
so a later retry can finish cleanup; monitor worker/task errors until that retry
succeeds.

Once enqueued, a temporarily missing worker or a failed metadata cleanup uses the existing
loop-retry policy (`MasterRateLimitedError`) and its configured retry budget.
The task retains the route until cleanup succeeds. Exhausting that budget still
requires recovery and another delete request; retries are not unlimited.

Template commit preserves sandbox lookup errors, including worker unavailability,
instead of translating database or worker failures into sandbox absence.

The existing explicitly marked node-loss and node-disposition cleanup paths are
preserved. This change adds no automatic age-out or force-delete path based only
on a missing worker cache entry. Before administrative recovery, fence the old worker and verify
that its VM cannot resume, identify any migrated or paused owner, and reconcile
snapshot and volume references. Do not delete the specification or release
storage references solely because a heartbeat or route is missing. A dedicated
force-delete API needs an explicit fencing contract and is separate from normal
retry behavior.
