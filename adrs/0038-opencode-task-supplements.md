# ADR 0038: OpenCode task supplements

Status: Proposed

Date: 2026-12-14

## Context

Multica negotiates steering per run. OpenCode 2.5.1 exposes the upstream ACP steering extension.

## Decision

The Docker adapter offers Multica `task-supplement-v1` for issue and chat runs
when the pinned image reports OpenCode 2.5.1, the Multica relay and CLI are
configured, and the adapter launches its standard ACP command. The server must
echo the capability on the fenced task start. The adapter checks ACP initialize
metadata and waits for activity on the root prompt before claiming messages.

| Runtime path | Supplement delivery |
|---|---|
| Docker, verified OpenCode 2.5.1, standard ACP, with Multica relay | Negotiated per issue or chat run |
| Docker, older OpenCode, custom ACP command or no Multica relay | Unavailable |
| Kubernetes OpenCode | Unavailable |
| Lifecycle probe and run-only tasks | Unavailable |

Attachments use `multica attachment download` with the run's existing task
credential via the Multica relay. The controller forwards IDs and metadata in
the steering message. Multica keeps its attachment authorization policy.

## Consequences

Claims are serial. A lost acknowledgement is retried without another ACP
submission. A claim response lost after the server committed it leaves the
receipt delivering until the server settles the turn. The adapter stops
claiming after such an error to preserve order. OpenCode's upstream ACP
extension acknowledges admission at the next step boundary. It can leave a
message queued if the turn goes idle during admission, and provides no
caller-supplied idempotency key. The adapter avoids replaying an uncertain
ACP submission within the attempt.
