# ADR 0036: Kubernetes execution backend

Status: Accepted, verified with fake Kubernetes clients and local exec protocol tests.
Date: 2026-12-04

## Context

Galaxy needs the controller to move between nodes and run one OpenCode attempt per
Pod. The platform supplies the execution template, network policy, and namespace
permissions. [Galaxy Milestone #5](https://github.com/gently-whitesnow/galaxy/issues/68)
defines the deployment contract.

## Decision

Select Kubernetes with the optional `kubernetes` configuration. An OpenCode
configuration is required. Use the configured `cluster_uid` for local state
binding and acquire the namespace Lease before startup reconciliation or claiming.
The Kubernetes controller image runs as UID/GID 65532 with the same drain contract
as the Docker image. Docker remains the default backend.

Read the approved namespaced `SandboxTemplate` for each launch. Create a direct
`Sandbox` with the attempt's shutdown deadline and deletion policy. The template
supplies the Pod images, security context, network identity and resources. For a
retained conversation, replace only the workdir volume source with its Session PVC.
Use the template's empty workdir volume for episodic attempts.

PVC annotations and labels record the conversation, generation, opaque workdir ID,
last use and active attempt. Resource versions serialize reservations against other
writers and collection. If a bound workdir prevents startup before the deadline,
reserve its generation and try a provisional PVC once. Confirm scheduling
evidence against the specific node associated with the bound PVC. Commit the
candidate after its Pod is ready, then retire the old generation. Reconcile and
collection remove unreferenced provisional PVCs. The adapter sees a fresh workdir ID
and reports lost continuity when Multica supplied a prior session. Delete Sandboxes
conditionally by UID and keep referenced PVCs until the backing Pods are gone.

Use `pods/exec` with WebSocket, falling back to SPDY only after a rejected upgrade.
The installed helper receives sensitive env values in an initial stdin frame.
Keep the ACP streams separate and allow ten seconds for task protocol cancellation.
Lease loss cancels exec transports immediately.

### Configuration

In-cluster controllers use the namespaced service account and the Pod UUID from
`POD_UID`. The Lease name is `multica-sandbox-<daemon>`. An external controller can
supply `kubernetes.kubeconfig` and set `holder_identity`, which otherwise uses
`POD_UID` or the hostname.
The default local admission cap is one active attempt. Set
`kubernetes.max_concurrent` explicitly to zero to defer concurrency to Multica.

`kubernetes.storage_class` defaults to the cluster's default StorageClass.
`workdir_size` defaults to `2Gi` and `startup_timeout` to `150s`. Under
`opencode.sessions`, `ttl`, `grace`, `max` and `interval` default to `72h`,
`24h`, 12 and `2h`. Git and forge relays require loopback forwarding and are
refused in this mode.

## Consequences

The controller needs namespaced rights for the approved template, Sandboxes, Pods,
exec, PVCs and the named Lease. Scheduling-based recovery also uses `get` on
the individual Node. Denied or inconclusive node lookups preserve the session
generation. Kubernetes enforces conditional object changes.
Lease loss cancels the controller's work and closes its relay listeners. Already
submitted requests and the controller's local outbox can still be affected by
failover. The platform must provide storage with the intended binding policy and
enforce execution network access outside the application.
