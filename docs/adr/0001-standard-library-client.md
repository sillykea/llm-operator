# 1. A standard-library API client instead of client-go

Status: accepted

## Context

Almost every Go operator is built on client-go and controller-runtime. They
bring typed clients for every built-in resource, shared informer caches,
work queues, leader election and code generation for CRDs.

This operator touches nine resource types, writes them all with server-side
apply, and reads one custom resource. It also follows the rule from
llm-gateway's ADR 1: a small surface you can read end to end, and no
dependency tree to keep patched.

## Decision

Talk to the API server over HTTP with the standard library, as JSON, and
write the four pieces a controller needs ourselves: the client
(`internal/kube`), the watch loop and work queue (`internal/controller`),
and leader election (`internal/leader`).

## What that costs

- **No shared informer cache.** Reconcile reads the LLMDeployment with a GET
  instead of from a local cache, and the gateway sync lists every
  LLMDeployment. At tens of models and a reconcile per change that is a few
  requests a second at most. At thousands of objects a cache would be the
  first thing to add.
- **No typed objects for built-ins.** Rendered objects are maps. The render
  tests and kubeconform check their shape instead of the compiler.
- **Correctness is ours to prove.** The guarantees controller-runtime gives
  are tested here directly: the queue never hands a key to two workers and
  never loses a change made during processing; watches relist on 410 Gone;
  a leader stops working the moment it cannot renew. `internal/kube/kubetest`
  is an in-memory API server with resourceVersions, conflicts, apply and
  status semantics, so the tests exercise the protocol, not a mock of it.

## What it buys

- About 3,300 lines of Go with no dependencies outside the standard library.
  There is no `go.sum` at all, and govulncheck only has the Go toolchain to
  check.
- Every request the operator makes is in one file and can be read in a
  sitting, which matters when debugging RBAC or apply conflicts.
- A 7 MB static binary.

## When to revisit

Move to controller-runtime if the operator grows conversion webhooks,
admission webhooks, or more than a few resource types of its own. Those are
where the framework saves real work.
