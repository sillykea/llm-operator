# 4. KEDA and the Prometheus Operator are optional

Status: accepted

## Context

A new cluster may not have KEDA or the Prometheus Operator yet. An operator
that refuses to run without them makes the first deployment harder than it
needs to be, and one that fails to apply a ScaledObject on every reconcile
fills the logs and never reports Ready.

## Decision

- Before rendering, check discovery for `keda.sh/v1alpha1 scaledobjects` and
  `monitoring.coreos.com/v1 prometheusrules`. Cache the answer for five
  minutes.
- Without KEDA, run `max(minReplicas, 1)` fixed replicas and report
  `Autoscaling=False, reason KEDANotInstalled`. Minimum 1, because a pool at
  zero with nothing to wake it would never serve.
- Without the Prometheus Operator, skip the ServiceMonitor and
  PrometheusRule and report `Monitoring=False`.
- Neither makes `Ready` false: a supported setup is not a failure.

## Consequences

- Installing KEDA is picked up within five minutes, with no restart.
  `TestKEDAInstalledLaterIsPickedUp` covers it.
- Uninstalling KEDA deletes its CRD and with it every ScaledObject, and the
  operator goes back to fixed replicas on the next check.
- The demand trigger reads the gateway's metrics. With KEDA but no
  Prometheus, the ScaledObject is applied but its queries fail, and KEDA
  reports that on the ScaledObject's own status.
