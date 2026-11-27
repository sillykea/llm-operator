// Package render turns an LLMDeployment into the Kubernetes objects that
// serve it. Everything here is a pure function of the resource and the
// cluster's capabilities, so the whole output is testable without a
// cluster, and the controller only has to apply what comes back.
package render

import (
	"fmt"
	"strings"

	"github.com/sillykea/llm-operator/internal/api"
	"github.com/sillykea/llm-operator/internal/kube"
)

// Capabilities are the optional APIs found in the cluster.
type Capabilities struct {
	KEDA       bool // keda.sh ScaledObjects
	Monitoring bool // Prometheus Operator ServiceMonitors and PrometheusRules
}

// Options are operator-wide settings.
type Options struct {
	PrometheusURL string // what KEDA queries
}

// Labels every object gets.
const (
	LabelManagedBy  = "app.kubernetes.io/managed-by"
	LabelInstance   = "app.kubernetes.io/instance"
	LabelDeployment = api.Group + "/deployment"
	ManagerName     = "llm-operator"
)

// ManagedSelector selects every object the operator created for d.
func ManagedSelector(name string) string {
	return LabelManagedBy + "=" + ManagerName + "," + LabelDeployment + "=" + name
}

// Provider is the provider name the model has in the gateway's config.
// It is also the "provider" label on the gateway's metrics.
func Provider(d *api.LLMDeployment) string {
	return d.Metadata.Namespace + "-" + d.Metadata.Name
}

// Endpoint is the in-cluster base URL of the model's Service.
func Endpoint(d *api.LLMDeployment) string {
	return fmt.Sprintf("http://%s.%s.svc:8000", d.Metadata.Name, d.Metadata.Namespace)
}

// All renders every object for d. spec must already be defaulted.
func All(d *api.LLMDeployment, spec api.Spec, caps Capabilities, opt Options) []kube.Object {
	objs := []kube.Object{
		Deployment(d, spec, caps.KEDA),
		Service(d),
		PDB(d),
	}
	if caps.KEDA {
		objs = append(objs, ScaledObject(d, spec, opt.PrometheusURL))
	}
	if caps.Monitoring {
		objs = append(objs, ServiceMonitor(d), PrometheusRule(d, spec))
	}
	return objs
}

func labels(d *api.LLMDeployment) kube.Object {
	return kube.Object{
		"app.kubernetes.io/name":      "vllm",
		LabelInstance:                 d.Metadata.Name,
		"app.kubernetes.io/component": "inference",
		LabelManagedBy:                ManagerName,
		LabelDeployment:               d.Metadata.Name,
	}
}

func selector(d *api.LLMDeployment) kube.Object {
	return kube.Object{"app.kubernetes.io/name": "vllm", LabelInstance: d.Metadata.Name}
}

// meta is the metadata of an owned object: deleting the LLMDeployment
// deletes it through the garbage collector.
func meta(d *api.LLMDeployment) kube.Object {
	return kube.Object{
		"name":      d.Metadata.Name,
		"namespace": d.Metadata.Namespace,
		"labels":    labels(d),
		"ownerReferences": []any{kube.Object{
			"apiVersion":         api.Group + "/" + api.Version,
			"kind":               api.Kind,
			"name":               d.Metadata.Name,
			"uid":                d.Metadata.UID,
			"controller":         true,
			"blockOwnerDeletion": true,
		}},
	}
}

// Deployment runs vLLM. With KEDA it leaves the replica count out, so
// applying never fights the HPA; without, it runs max(minReplicas, 1).
func Deployment(d *api.LLMDeployment, s api.Spec, keda bool) kube.Object {
	args := []any{
		"--model=" + s.Model,
		"--served-model-name=" + s.ServedName,
		fmt.Sprintf("--max-model-len=%d", s.MaxModelLen),
		fmt.Sprintf("--max-num-seqs=%d", s.MaxNumSeqs),
		"--gpu-memory-utilization=0.90",
		"--disable-log-requests",
	}
	if s.GPUs > 1 {
		args = append(args, fmt.Sprintf("--tensor-parallel-size=%d", s.GPUs))
	}
	env := []any{kube.Object{"name": "HF_HOME", "value": "/models"}}
	if s.HFTokenSecret != "" {
		env = append(env, kube.Object{"name": "HF_TOKEN", "valueFrom": kube.Object{
			"secretKeyRef": kube.Object{"name": s.HFTokenSecret, "key": "token"}}})
	}
	gpus := fmt.Sprint(s.GPUs)
	mem := fmt.Sprintf("%dGi", 14*s.GPUs)
	probe := func(period, failures int) kube.Object {
		return kube.Object{"httpGet": kube.Object{"path": "/health", "port": "http"},
			"periodSeconds": period, "failureThreshold": failures}
	}

	spec := kube.Object{
		"selector": kube.Object{"matchLabels": selector(d)},
		// GPUs are the scarce resource: replace replicas one at a time
		// rather than asking for an extra GPU during a rollout.
		"strategy": kube.Object{"type": "RollingUpdate",
			"rollingUpdate": kube.Object{"maxSurge": 0, "maxUnavailable": 1}},
		"template": kube.Object{
			"metadata": kube.Object{"labels": labels(d)},
			"spec": kube.Object{
				"terminationGracePeriodSeconds": 120,
				"nodeSelector":                  kube.Object{"karpenter.sh/nodepool": s.NodePool},
				"tolerations": []any{kube.Object{
					"key": "nvidia.com/gpu", "operator": "Exists", "effect": "NoSchedule"}},
				"containers": []any{kube.Object{
					"name":  "vllm",
					"image": s.Image,
					"args":  args,
					"env":   env,
					"ports": []any{kube.Object{"name": "http", "containerPort": 8000}},
					"resources": kube.Object{
						"requests": kube.Object{"cpu": fmt.Sprint(3 * s.GPUs), "memory": mem, "nvidia.com/gpu": gpus},
						"limits":   kube.Object{"memory": mem, "nvidia.com/gpu": gpus},
					},
					"startupProbe":   probe(5, 120), // ten minutes to download and load weights
					"readinessProbe": probe(5, 2),
					"livenessProbe":  probe(15, 4),
					"lifecycle": kube.Object{"preStop": kube.Object{
						"sleep": kube.Object{"seconds": 10}}},
					"securityContext": kube.Object{
						"allowPrivilegeEscalation": false,
						"capabilities":             kube.Object{"drop": []any{"ALL"}}},
					"volumeMounts": []any{
						kube.Object{"name": "models", "mountPath": "/models"},
						kube.Object{"name": "shm", "mountPath": "/dev/shm"},
					},
				}},
				"volumes": []any{
					kube.Object{"name": "models", "emptyDir": kube.Object{"sizeLimit": fmt.Sprintf("%dGi", 40*s.GPUs)}},
					kube.Object{"name": "shm", "emptyDir": kube.Object{"medium": "Memory", "sizeLimit": fmt.Sprintf("%dGi", 2*s.GPUs)}},
				},
			},
		},
	}
	if !keda {
		spec["replicas"] = max(*s.Scaling.MinReplicas, 1)
	}
	return kube.Object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta(d), "spec": spec}
}

// Service exposes the replicas on port 8000.
func Service(d *api.LLMDeployment) kube.Object {
	return kube.Object{
		"apiVersion": "v1", "kind": "Service", "metadata": meta(d),
		"spec": kube.Object{
			"selector": selector(d),
			"ports":    []any{kube.Object{"name": "http", "port": 8000, "targetPort": "http"}},
		},
	}
}

// PDB lets node consolidation take one replica at a time. maxUnavailable,
// because the pool may legitimately be at zero.
func PDB(d *api.LLMDeployment) kube.Object {
	return kube.Object{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta(d),
		"spec": kube.Object{"maxUnavailable": 1, "selector": kube.Object{"matchLabels": selector(d)}},
	}
}

// DemandQuery is the gateway's demand on this model, in requests per
// second. It is the only signal there is while the pool is at zero. Each
// half defaults to 0 on its own: the breaker metric does not exist until
// the breaker first opens.
func DemandQuery(d *api.LLMDeployment) string {
	p := Provider(d)
	return fmt.Sprintf(`(sum(rate(llm_gateway_requests_total{provider=%q}[2m])) or vector(0)) + (sum(rate(llm_gateway_breaker_skips_total{provider=%q}[2m])) or vector(0))`, p, p)
}

// QueueQuery is running plus waiting requests across the replicas.
func QueueQuery(d *api.LLMDeployment) string {
	sel := fmt.Sprintf(`namespace=%q, service=%q`, d.Metadata.Namespace, d.Metadata.Name)
	return fmt.Sprintf(`(sum(vllm:num_requests_running{%s}) or vector(0)) + (sum(vllm:num_requests_waiting{%s}) or vector(0))`, sel, sel)
}

// ScaledObject scales between minReplicas and maxReplicas: woken from
// zero by gateway demand, scaled by queue depth once up.
func ScaledObject(d *api.LLMDeployment, s api.Spec, prometheus string) kube.Object {
	sc := s.Scaling
	return kube.Object{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": meta(d),
		"spec": kube.Object{
			"scaleTargetRef":  kube.Object{"name": d.Metadata.Name},
			"minReplicaCount": *sc.MinReplicas,
			"maxReplicaCount": sc.MaxReplicas,
			"pollingInterval": 15,
			"cooldownPeriod":  sc.CooldownSeconds,
			"advanced": kube.Object{"horizontalPodAutoscalerConfig": kube.Object{"behavior": kube.Object{
				"scaleUp": kube.Object{
					"stabilizationWindowSeconds": 0,
					"policies": []any{
						kube.Object{"type": "Percent", "value": 100, "periodSeconds": 15},
						kube.Object{"type": "Pods", "value": 4, "periodSeconds": 15},
					},
					"selectPolicy": "Max",
				},
				"scaleDown": kube.Object{
					"stabilizationWindowSeconds": 300,
					"policies":                   []any{kube.Object{"type": "Pods", "value": 1, "periodSeconds": 60}},
				},
			}}},
			"triggers": []any{
				kube.Object{"type": "prometheus", "name": "gateway-demand", "metadata": kube.Object{
					"serverAddress": prometheus,
					"query":         DemandQuery(d),
					// Only wakes the pool; the high threshold keeps it out of scaling.
					"threshold":           "1000",
					"activationThreshold": trimFloat(float64(sc.ActivationRequestsPerMinute) / 60),
				}},
				kube.Object{"type": "prometheus", "name": "queue-depth", "metadata": kube.Object{
					"serverAddress":       prometheus,
					"query":               QueueQuery(d),
					"threshold":           fmt.Sprint(sc.TargetQueueDepth),
					"activationThreshold": "0",
				}},
			},
		},
	}
}

// ServiceMonitor scrapes vLLM's metrics from every ready replica.
func ServiceMonitor(d *api.LLMDeployment) kube.Object {
	return kube.Object{
		"apiVersion": "monitoring.coreos.com/v1", "kind": "ServiceMonitor", "metadata": meta(d),
		"spec": kube.Object{
			"selector":  kube.Object{"matchLabels": selector(d)},
			"endpoints": []any{kube.Object{"port": "http", "path": "/metrics", "interval": "15s"}},
		},
	}
}

// PrometheusRule records what the model costs and alerts when it is not
// starting, slow, or over budget.
func PrometheusRule(d *api.LLMDeployment, s api.Spec) kube.Object {
	ns, name := d.Metadata.Namespace, d.Metadata.Name
	dep := fmt.Sprintf(`namespace=%q, deployment=%q`, ns, name)
	svc := fmt.Sprintf(`namespace=%q, service=%q`, ns, name)
	hourly := float64(s.GPUs) * s.Cost.GPUHourlyUSD
	ruleLabels := kube.Object{"namespace": ns, "llm_deployment": name}
	runbook := "https://github.com/sillykea/llm-operator/blob/main/docs/runbook.md#"

	gpuCost := fmt.Sprintf(`(sum(kube_deployment_status_replicas{%s}) or vector(0)) * %s`, dep, trimFloat(hourly))
	tokens := fmt.Sprintf(`(sum(rate(vllm:prompt_tokens_total{%s}[5m])) or vector(0)) + (sum(rate(vllm:generation_tokens_total{%s}[5m])) or vector(0))`, svc, svc)

	rules := []any{
		kube.Object{"record": "llm:gpu_cost_usd_per_hour", "expr": gpuCost, "labels": ruleLabels},
		kube.Object{"record": "llm:pool_cost_usd_per_1k_tokens",
			"expr":   fmt.Sprintf(`(%s) / 3600 / ((%s) > 0) * 1000`, gpuCost, tokens),
			"labels": ruleLabels},
		kube.Object{"alert": "LLMDeploymentReplicasNotStarting",
			"expr": fmt.Sprintf(`kube_deployment_spec_replicas{%s} > kube_deployment_status_replicas_available{%s}`, dep, dep),
			"for":  "10m", "labels": kube.Object{"severity": "critical"},
			"annotations": kube.Object{
				"summary": fmt.Sprintf("%s/%s replicas have been unavailable for 10 minutes", ns, name),
				"runbook": runbook + "replicas-not-starting"}},
		kube.Object{"alert": "LLMDeploymentSlowFirstToken",
			"expr": fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(vllm:time_to_first_token_seconds_bucket{%s}[5m]))) > 5`, svc),
			"for":  "10m", "labels": kube.Object{"severity": "warning"},
			"annotations": kube.Object{
				"summary": fmt.Sprintf("%s/%s p95 time to first token is over 5s", ns, name),
				"runbook": runbook + "slow-first-token"}},
	}
	if s.Cost.MonthlyBudgetUSD > 0 {
		rules = append(rules, kube.Object{"alert": "LLMDeploymentOverBudget",
			// A day's average replica count, priced over a 730-hour month.
			"expr": fmt.Sprintf(`avg_over_time((sum(kube_deployment_status_replicas{%s}) or vector(0))[1d:5m]) * %s * 730 > %s`,
				dep, trimFloat(hourly), trimFloat(s.Cost.MonthlyBudgetUSD)),
			"for": "1h", "labels": kube.Object{"severity": "warning"},
			"annotations": kube.Object{
				"summary": fmt.Sprintf("%s/%s is on course to spend more than $%s this month", ns, name, trimFloat(s.Cost.MonthlyBudgetUSD)),
				"runbook": runbook + "over-budget"}})
	}
	return kube.Object{
		"apiVersion": "monitoring.coreos.com/v1", "kind": "PrometheusRule", "metadata": meta(d),
		"spec": kube.Object{"groups": []any{kube.Object{"name": "llm-" + name, "rules": rules}}},
	}
}

func trimFloat(f float64) string {
	s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", f), "0"), ".")
	if s == "" || s == "-0" {
		return "0"
	}
	return s
}
