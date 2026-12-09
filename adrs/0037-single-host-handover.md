# ADR 0037: Single-host controller handover

Status: Proposed
Date: 2026-12-09

## Context

Sequential retirement (ADR 0031) pauses the queue until the longest attempt
finishes. Changing runtime IDs also changes session continuity. This proposal
targets two Docker slots on one host with one logical Multica runtime, no new
Multica endpoints, and no new service. Other installations keep sequential drain.

## Decision

- A host-local claim lock admits only one claimant for a daemon identity. The
  candidate starts without it. The predecessor pauses claims and releases it
  only once claim requests and any in-flight `Start` calls have settled. Use
  a shared local bind mount for stable lock files; never unlink a live lock file.
- Each slot owns a durable attempt journal, state, terminal outbox and relay
  addresses. Persist the task ID, runtime ID and dispatch timestamp **before**
  `Start`, and persist `started` after the server acknowledges it but before
  launching any workload. A crash between those writes leaves an ambiguous
  `claimed` record. Never use that record alone to fail a task by ID. Report or
  durably queue terminal results before removing the journal record. No prompts
  or credentials belong in the journal.
- The successor does not call runtime-wide `recover-orphans` during handover.
  On proof of predecessor death, take its slot lock and settle its outbox,
  including reports deferred by backoff. Quarantined or unresolved reports block
  recovery. Confirm remaining workloads are stopped and skip tasks already
  terminal on the server before reporting any failure. A deferred result cannot
  authorize removing a journal entry until the outbox syncs its directory after
  publishing that result.
  Keep claims serialized with recovery when an old task ID could be reclaimed.
  Never fail an unstarted or ambiguous dispatch by task ID: reclaim can reuse
  that ID and terminal callbacks do not carry a dispatch fence. Leave claims
  abandoned before `Start` to the server's stale-dispatch reclaim. If the owner,
  start state or shutdown cannot be established, stop the handover rather than
  retry a possibly live task. If `Start` may have succeeded but its acknowledgement
  never reached the journal, Multica could keep the task `running` under the
  shared heartbeat. This requires operator reconciliation with claims stopped;
  the initial handover cannot promise unattended recovery in that window.
- Scope Docker cleanup by slot, not just daemon identity. Keep session names
  stable and require an exclusive session lock across processes, including
  cleanup; do not allow concurrent mutation of the same workspace volume.
- Enable the mode only on server builds covered by the same-runtime contract
  test: stale dispatch reclamation, terminal failure of an individual running
  task, retry isolation, and session pointers. A version label alone is not a
  compatibility guarantee; unverified servers use sequential drain.

## Consequences

No agent reassignment is needed. A single host and intact local state are part
of the trust model. Host/storage loss, cross-host failover and production
activation are out of scope. The contract test checks server behavior, not
container isolation or real process death. Those remain rollout gates, along
with an overlapping two-controller run and a normal resume of the live session.
