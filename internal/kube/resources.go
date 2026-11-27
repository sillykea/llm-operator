package kube

import "github.com/sillykea/llm-operator/internal/api"

// The resources the operator reads and writes.
var (
	LLMDeployments  = Resource{Group: api.Group, Version: api.Version, Resource: api.Plural, Kind: api.Kind, Namespaced: true}
	Deployments     = Resource{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment", Namespaced: true}
	Services        = Resource{Version: "v1", Resource: "services", Kind: "Service", Namespaced: true}
	ConfigMaps      = Resource{Version: "v1", Resource: "configmaps", Kind: "ConfigMap", Namespaced: true}
	PDBs            = Resource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets", Kind: "PodDisruptionBudget", Namespaced: true}
	Leases          = Resource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases", Kind: "Lease", Namespaced: true}
	ScaledObjects   = Resource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects", Kind: "ScaledObject", Namespaced: true}
	PrometheusRules = Resource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheusrules", Kind: "PrometheusRule", Namespaced: true}
	ServiceMonitors = Resource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors", Kind: "ServiceMonitor", Namespaced: true}
)

// ByKind finds a resource from an object's apiVersion and kind.
func ByKind(apiVersion, kind string) (Resource, bool) {
	for _, r := range []Resource{LLMDeployments, Deployments, Services, ConfigMaps, PDBs, Leases, ScaledObjects, PrometheusRules, ServiceMonitors} {
		if r.APIVersion() == apiVersion && r.Kind == kind {
			return r, true
		}
	}
	return Resource{}, false
}
