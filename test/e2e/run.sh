#!/usr/bin/env bash
# End-to-end test on a kind cluster: the operator as config/ installs it
# (CRD, RBAC, two leader-elected replicas), real KEDA, the Prometheus
# Operator's CRDs and the real llm-gateway. It checks:
#
#   1. the API server enforces the CRD's schema and its CEL rule
#   2. each sample becomes a Deployment, Service, PDB, ScaledObject,
#      ServiceMonitor and PrometheusRule, owned by the LLMDeployment
#   3. status conditions report Ready, Autoscaling, Monitoring and GatewayRoute
#   4. the merged gateway config gets a provider per model, and the real
#      gateway rolls onto it and becomes ready (so the config is valid)
#   5. deleting a model removes what it owned and its gateway route
#   6. killing the leader hands over to the standby, which keeps reconciling
#
# Needs: kind cluster in the current context, kubectl, helm, docker.
set -euo pipefail
cd "$(dirname "$0")/../.."

log() { printf '\n=== %s  %s\n' "$(date +%T)" "$*"; }

until_ok() {
  local timeout=$1 what=$2; shift 2
  local deadline=$((SECONDS + timeout))
  until "$@" >/dev/null 2>&1; do
    if (( SECONDS > deadline )); then
      echo "FAILED after ${timeout}s: $what" >&2
      return 1
    fi
    sleep 2
  done
  echo "ok: $what"
}

cond() { # cond <name> <type>: prints status/reason
  kubectl -n inference get llmd "$1" -o jsonpath="{.status.conditions[?(@.type==\"$2\")].status}/{.status.conditions[?(@.type==\"$2\")].reason}"
}
cond_is() { [[ "$(cond "$1" "$2")" == "$3" ]]; }
exists() { kubectl -n "$1" get "$2" "$3"; }
gone() { ! kubectl -n "$1" get "$2" "$3"; }
config() { kubectl -n llm-gateway get cm llm-gateway-config -o jsonpath='{.data.gateway\.json}'; }
routed() { config | grep -q "\"name\": \"$1\""; }
not_routed() { ! config | grep -q "\"name\": \"$1\""; }
leader() { kubectl -n llm-operator get lease llm-operator -o jsonpath='{.spec.holderIdentity}'; }
gateway_on_current_config() {
  local want got
  want=$(kubectl -n llm-gateway get cm llm-gateway-config -o jsonpath='{.metadata.annotations.llm\.sillykea\.dev/gateway-config-hash}')
  got=$(kubectl -n llm-gateway get deploy llm-gateway -o jsonpath='{.spec.template.metadata.annotations.llm\.sillykea\.dev/gateway-config-hash}')
  [[ -n "$want" && "$want" == "$got" ]] && kubectl -n llm-gateway rollout status deploy/llm-gateway --timeout=5s
}

dump() {
  log "diagnostics"
  kubectl get pods -A -o wide || true
  kubectl -n inference get llmd -o yaml || true
  kubectl -n llm-operator logs -l app.kubernetes.io/name=llm-operator --tail=50 --prefix || true
  kubectl -n llm-gateway get cm llm-gateway-config -o yaml || true
  kubectl -n llm-gateway logs deploy/llm-gateway --tail=30 || true
}
trap dump ERR

log "installing KEDA and the Prometheus Operator CRDs"
helm repo add kedacore https://kedacore.github.io/charts >/dev/null
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null
helm upgrade --install keda kedacore/keda -n keda --create-namespace --version 2.16.1 --wait --timeout 4m
helm upgrade --install prometheus-crds prometheus-community/prometheus-operator-crds --wait

log "building and installing the operator from config/"
docker build -q -t llm-operator:e2e .
kind load docker-image llm-operator:e2e --name "${KIND_CLUSTER:-kind}"
kubectl create namespace llm-gateway
kubectl create namespace inference
kubectl apply -f config/samples/gateway-base.yaml
kubectl apply -k config/
kubectl wait --for=condition=Established crd/llmdeployments.llm.sillykea.dev --timeout=60s
kubectl -n llm-operator patch deploy llm-operator --type=json -p '[
  {"op":"replace","path":"/spec/template/spec/containers/0/image","value":"llm-operator:e2e"},
  {"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Never"}]'
kubectl -n llm-operator rollout status deploy/llm-operator --timeout=3m
until_ok 60 "a leader is elected" bash -c '[[ -n "$(kubectl -n llm-operator get lease llm-operator -o jsonpath="{.spec.holderIdentity}")" ]]'
echo "leader: $(leader)"
kubectl apply -f test/e2e/gateway.yaml

log "1. the API server enforces the schema and the CEL rule"
for f in config/samples/invalid/*.yaml; do
  if kubectl apply -f "$f" 2>/dev/null; then echo "ACCEPTED $f" >&2; false; fi
  echo "rejected: $f"
done
if kubectl apply -f - 2>/dev/null <<YAML
apiVersion: llm.sillykea.dev/v1alpha1
kind: LLMDeployment
metadata: { name: bad-range, namespace: inference }
spec:
  model: meta-llama/Llama-3.1-8B-Instruct
  scaling: { minReplicas: 5, maxReplicas: 2 }
YAML
then echo "ACCEPTED minReplicas > maxReplicas" >&2; false; fi
echo "rejected: minReplicas > maxReplicas (CEL)"

log "2. the samples become their objects"
kubectl apply -f config/samples/llama-8b.yaml -f config/samples/qwen-coder.yaml
for m in llama-8b qwen-coder; do
  for kind in deployment service poddisruptionbudget scaledobject servicemonitor prometheusrule; do
    until_ok 60 "$m $kind" exists inference "$kind" "$m"
  done
done
owner=$(kubectl -n inference get deploy llama-8b -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}')
[[ "$owner" == "LLMDeployment/llama-8b" ]] || { echo "owner reference: $owner" >&2; false; }
args=$(kubectl -n inference get deploy qwen-coder -o jsonpath='{.spec.template.spec.containers[0].args}')
[[ "$args" == *"--tensor-parallel-size=2"* ]] || { echo "qwen-coder args: $args" >&2; false; }
echo "ok: owner references and tensor parallelism"

log "3. status conditions"
for m in llama-8b qwen-coder; do
  until_ok 60 "$m Ready" cond_is "$m" Ready True/Applied
  until_ok 30 "$m Autoscaling" cond_is "$m" Autoscaling True/KEDA
  until_ok 30 "$m Monitoring" cond_is "$m" Monitoring True/PrometheusOperator
  until_ok 60 "$m GatewayRoute" cond_is "$m" GatewayRoute True/Routed
done
kubectl -n inference get llmd

log "4. the gateway runs on the merged config"
until_ok 60 "llama-8b in the gateway config" routed inference-llama-8b
until_ok 60 "qwen-coder in the gateway config" routed inference-qwen-coder
until_ok 180 "the gateway rolled onto the current config and is ready" gateway_on_current_config
models=$(kubectl -n llm-gateway run models --rm -i --restart=Never --image=curlimages/curl:8.11.1 -- \
  curl -s -H 'Authorization: Bearer e2e-key' http://$(kubectl -n llm-gateway get pod -l app.kubernetes.io/name=llm-gateway -o jsonpath='{.items[0].status.podIP}'):8080/v1/models)
echo "$models"
for alias in chat-default chat-private code chat-hosted; do
  [[ "$models" == *"\"$alias\""* ]] || { echo "gateway does not serve $alias" >&2; false; }
done
echo "ok: the gateway serves the base alias and every model's aliases"

log "5. deleting a model removes its objects and its route"
kubectl -n inference delete llmd qwen-coder
until_ok 90 "qwen-coder Deployment garbage-collected" gone inference deployment qwen-coder
until_ok 60 "qwen-coder route removed" not_routed inference-qwen-coder
until_ok 180 "the gateway rolled onto the config without it" gateway_on_current_config

log "6. the standby takes over when the leader dies"
old=$(leader)
kubectl -n llm-operator delete pod "$old" --wait=false
until_ok 90 "a new leader" bash -c "[[ -n \"\$(kubectl -n llm-operator get lease llm-operator -o jsonpath='{.spec.holderIdentity}')\" && \"\$(kubectl -n llm-operator get lease llm-operator -o jsonpath='{.spec.holderIdentity}')\" != '$old' ]]"
echo "leader: $old -> $(leader)"
kubectl apply -f - <<YAML
apiVersion: llm.sillykea.dev/v1alpha1
kind: LLMDeployment
metadata: { name: after-failover, namespace: inference }
spec:
  model: Qwen/Qwen2.5-1.5B-Instruct
YAML
until_ok 60 "the new leader reconciles" cond_is after-failover Ready True/Applied

log "passed"
