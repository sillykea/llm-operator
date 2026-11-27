# Runbook

Alerts from the PrometheusRule the operator creates per model, then
problems with the operator itself.

## Replicas not starting

`LLMDeploymentReplicasNotStarting`: fewer replicas available than desired
for 10 minutes. A normal cold start takes 2 to 3 minutes.

```bash
kubectl -n <ns> get pods -l app.kubernetes.io/instance=<name>
kubectl -n <ns> describe pod <pending-pod>
kubectl get nodeclaims
```

- **Pending, no node**: Karpenter has no GPU capacity of the requested type.
  Check the NodePool named in `spec.nodePool` and the NodeClaim's events.
- **Running, not ready**: `kubectl logs` shows the weight download, a 403
  from Hugging Face (check `spec.hfTokenSecret`) or `CUDA out of memory`
  (lower `maxModelLen`, or raise `gpus`).

## Slow first token

`LLMDeploymentSlowFirstToken`: p95 over 5 seconds for 10 minutes. With a
queue, the pool is short of replicas: check the ScaledObject
(`kubectl describe scaledobject <name>`) and whether `maxReplicas` is
reached. Without one, prompts got longer.

## Over budget

`LLMDeploymentOverBudget`: a day's average replica count, priced at
`gpus × gpuHourlyUSD` over a 730-hour month, is above `monthlyBudgetUSD`.

- Check `llm:pool_cost_usd_per_1k_tokens`. If it rose, replicas are up but
  not busy: raise `targetQueueDepth` or lower `cooldownSeconds`.
- If traffic rose, it is a budget decision, not an incident.

## The operator

**A model shows `Ready=False`.** The message says which object failed to
apply and why. `forbidden` means RBAC: the ClusterRole in `config/rbac`
lists every verb the operator needs.

**`GatewayRoute=False`.** The reason says which rule applied: see the table
in ADR 3. `BaseConfigError` means the base ConfigMap is missing, has no
`gateway.json` key, or is not valid JSON.

**Nothing happens.** Check which replica leads and whether it is synced:

```bash
kubectl -n llm-operator get lease llm-operator -o jsonpath='{.spec.holderIdentity}'
kubectl -n llm-operator logs <leader-pod> | grep -E 'reconcile failed|watch failed'
```

`/metrics` on port 8080 has `llm_operator_reconciles_total{result="error"}`,
`llm_operator_queue_depth` and `llm_operator_watch_restarts_total`. Steady
`expired` restarts are normal; steady `error` restarts are not.
