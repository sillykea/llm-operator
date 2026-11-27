# 2. Server-side apply for everything the operator owns

Status: accepted

## Context

The operator creates a Deployment whose replica count KEDA's HPA changes,
and annotates the gateway's Deployment, which a person or Argo CD owns.
The usual alternative, get, change and update, has two problems: it
overwrites fields other controllers set, and it needs retry loops for
conflicts.

## Decision

Every write is a server-side apply (`PATCH` with
`application/apply-patch+yaml`) with `force=true`, under the field manager
`llm-operator`. The gateway annotation uses its own field manager,
`llm-operator-gateway`.

## Consequences

- The rendered Deployment leaves out `replicas` when KEDA is installed. The
  HPA's field manager owns it, and the operator's applies never touch it.
- A field the operator stops setting is removed, because it no longer owns
  it. One case to know: if KEDA is installed after a model was created
  without it, the operator drops `replicas` from its apply, the API server
  resets it to 1, and the HPA then sets it. This is a one-off, and harmless
  for a pool that was running a fixed count anyway.
- `force=true` takes ownership of a field another manager set. That is right
  for objects the operator creates, and why the gateway annotation is the
  only field it applies on an object it does not own.
- An apply that changes nothing does not create a new resourceVersion or a
  watch event, so applying everything on every reconcile is cheap.
