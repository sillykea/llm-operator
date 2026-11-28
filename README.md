# llm-operator

[![ci](https://github.com/sillykea/llm-operator/actions/workflows/ci.yml/badge.svg)](https://github.com/sillykea/llm-operator/actions/workflows/ci.yml)
[![e2e](https://github.com/sillykea/llm-operator/actions/workflows/e2e.yml/badge.svg)](https://github.com/sillykea/llm-operator/actions/workflows/e2e.yml)

A Kubernetes operator that turns one short resource into a production model deployment. You write what model you want, how far it may scale, which gateway aliases should reach it and what it may cost. The operator creates the vLLM Deployment on GPU nodes, the KEDA ScaledObject that scales it to zero, the monitoring and alerts, and the [llm-gateway](https://github.com/sillykea/llm-gateway) route with a hosted fallback, and keeps all of it in line with the spec.

```yaml
apiVersion: llm.sillykea.dev/v1alpha1
kind: LLMDeployment
metadata:
  name: llama-8b
  namespace: inference
spec:
  model: meta-llama/Llama-3.1-8B-Instruct
  scaling: { minReplicas: 0, maxReplicas: 8 }
  gateway:
    aliases: [chat-default, chat-private]
    fallback: [{ provider: openai, model: gpt-4o-mini }]
  cost: { gpuHourlyUSD: 0.80, monthlyBudgetUSD: 400 }
```

`kubectl get llmd` shows the model, whether it's ready, and whether it's serving, starting or scaled to zero.

It packages the setup from [inference-autoscaler](https://github.com/sillykea/inference-autoscaler), where each choice (scale on queue depth, wake from zero on gateway demand, count cost from node launch) is measured and argued, so adding a second or tenth model is one resource, not another 250 lines of YAML to copy and keep in step.

```mermaid
flowchart LR
    U[LLMDeployment] --> O[llm-operator]
    O -->|server-side apply| D[Deployment<br/>Service, PDB]
    O -->|if KEDA is installed| S[ScaledObject]
    O -->|if Prometheus Operator is installed| M[ServiceMonitor<br/>PrometheusRule]
    B[gateway base config<br/>written by a person] --> O
    O -->|merged config + hash| G[llm-gateway]
    D -. ready replicas .-> O
    O -->|conditions| U
```

## What it does

**Renders, then applies.** Every object is a pure function of the resource and what the cluster has installed (`internal/render`), applied with server-side apply under one field manager. Apply sends only the fields the operator owns, so it never fights the HPA over `replicas`, and a field it stops setting is removed rather than left behind ([ADR 2](docs/adr/0002-server-side-apply.md)). Owner references mean deleting the resource deletes everything it created.

**Works with what's there.** KEDA and the Prometheus Operator are optional, and the operator checks for them every five minutes. Without KEDA the model runs a fixed `max(minReplicas, 1)` replicas, and the `Autoscaling` condition says so. Installing KEDA later is picked up without a restart ([ADR 4](docs/adr/0004-optional-dependencies.md)).

**Owns the gateway's routes, not its config.** A person writes the gateway's base config (keys, hosted providers, limits) in a ConfigMap. The operator adds one provider and its aliases per model, writes the merged result to a second ConfigMap, and rolls the gateway by changing a hash annotation on its pod template. Conflicts follow one rule, oldest resource wins, and the loser's `GatewayRoute` condition says which resource holds the alias. A route is applied whole or not at all ([ADR 3](docs/adr/0003-gateway-config.md)).

**Reports what is actually happening.** Five conditions: `Ready` (everything applied), `Serving` (`Serving`, `Starting` or `ScaledToZero`), `Autoscaling`, `Monitoring` and `GatewayRoute`. Transition times only move when a status actually changes, and an unchanged status is never written back, because every write triggers another watch event and another reconcile.

**Alerts on cost.** The PrometheusRule records GPU spend per hour and cost per thousand tokens for each model, and alerts when a day's average spend, projected over a month, passes `monthlyBudgetUSD`.

## How it's built

The operator uses only Go's standard library: no client-go, no controller-runtime ([ADR 1](docs/adr/0001-standard-library-client.md)). The parts a controller framework provides are each small and tested on their own:

| Part | What it guarantees | Code |
|---|---|---|
| API client | get, list, watch, server-side apply, status patches; 404/409/410 as typed errors | `internal/kube` |
| Watch loop | list, then watch from that resourceVersion; relist on 410 Gone; a resync every 10 minutes as a safety net | `internal/controller` |
| Work queue | a key is never processed by two workers at once, changes during processing are not lost, retries back off exponentially | `internal/controller/queue.go` |
| Leader election | a Lease with optimistic concurrency; takeover only after expiry; released on shutdown; the leader stops work as soon as it loses the lease | `internal/leader` |
| CRD | generated from the Go types; a test fails if they drift apart | `internal/api` |

The tests run against `internal/kube/kubetest`, an in-memory API server with the semantics that matter here: resourceVersions and conflicts, label selectors, apply that leaves other managers' fields alone, the status subresource, generation bumps, discovery, owner-reference garbage collection, and watches that can be expired with a 410. They cover the whole loop: create a model and watch it get routed, a replica becoming ready, etcd compaction mid-watch, deleting the model and its route going away, a person editing the base config into a conflict, and the binary itself electing a leader, serving probes and releasing the lease on shutdown.

The race detector found one real bug: the readiness probe read a value the controller set at startup without a lock. It is now set once, when the controller is built. Writing an unchanged status back is the classic operator loop (every write is a watch event, every event a reconcile), so `TestUnchangedStatusIsNotRewritten` checks that three reconciles in a row with nothing changed write nothing.

**Tested on a real cluster in CI.** [test/e2e](test/e2e/run.sh) installs `config/` on kind with real KEDA, the Prometheus Operator's CRDs and the real llm-gateway, and checks that the API server enforces the schema and the CEL rule, that each sample becomes its owned objects with the right conditions, that the gateway rolls onto the merged config and serves every alias, that deleting a model removes its objects and its route, and that killing the leader hands over to the standby. It has not run on EKS with GPUs yet; [llm-gateway-platform](https://github.com/sillykea/llm-gateway-platform) deploys it there behind one switch (its ADR 8).

## Install

```bash
kubectl apply -k config/                         # CRD, RBAC, operator (2 replicas, leader-elected)
kubectl apply -f config/samples/gateway-base.yaml
kubectl apply -f config/samples/llama-8b.yaml
kubectl get llmd -n inference -w
```

Point the gateway at the merged config: mount the `llm-gateway-config` ConfigMap where it reads `gateway.json`. The operator rolls the gateway's Deployment when the config changes.

| Flag | Default | |
|---|---|---|
| `-gateway-base-config` | none | `namespace/name` of the ConfigMap a person writes |
| `-gateway-config` | none | `namespace/name` the operator writes the merged config to |
| `-gateway-deployment` | none | `namespace/name` of the gateway, rolled when the config changes |
| `-prometheus-url` | kube-prometheus-stack's service | what KEDA queries |
| `-leader-elect` | `true` | one active replica, elected with a Lease |
| `-kube-api` | in-cluster | run locally against `kubectl proxy` |

Without the gateway flags the operator manages models only, and `GatewayRoute` reads `GatewaySyncDisabled`.

## Develop

```bash
make test       # go test -race, with promtool checks if PROMTOOL is set
make crd        # regenerate config/crd from the Go types
make samples    # validate config/samples against the CRD schema
make manifests  # kubeconform
test/e2e/run.sh # on a kind cluster: needs kind, kubectl, helm, docker
go run ./cmd/llm-operator -kube-api http://127.0.0.1:8001 -leader-elect=false   # against kubectl proxy
```

## Layout

```
cmd/llm-operator        flags, probes, metrics, leader election, shutdown
internal/api            LLMDeployment types, defaults, validation, CRD generation
internal/render         spec -> Deployment, Service, PDB, ScaledObject, ServiceMonitor, PrometheusRule
internal/gateway        merging routes into the gateway's config, with conflict rules
internal/controller     watch loop, work queue, reconcile, status, gateway sync
internal/leader         Lease-based leader election
internal/kube           standard-library API client, and kubetest, the in-memory API server
config/                 CRD, RBAC, operator Deployment, samples
docs/                   ADRs and runbook
```

Related: [inference-autoscaler](https://github.com/sillykea/inference-autoscaler) (the scaling and cost design, with the simulation behind it), [llm-gateway](https://github.com/sillykea/llm-gateway), [llm-gateway-platform](https://github.com/sillykea/llm-gateway-platform).
