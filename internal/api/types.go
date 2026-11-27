// Package api defines the LLMDeployment resource: one model, served by vLLM
// on GPU nodes, scaled by KEDA, watched by Prometheus and routed through
// llm-gateway. The Go types are the source of truth; the CRD's schema in
// config/crd is generated from Schema() and a test keeps the two in step.
package api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	Group    = "llm.sillykea.dev"
	Version  = "v1alpha1"
	Kind     = "LLMDeployment"
	Plural   = "llmdeployments"
	Singular = "llmdeployment"

	DefaultImage = "vllm/vllm-openai:v0.8.5"
)

// LLMDeployment is the whole object as the API server returns it.
type LLMDeployment struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       Spec       `json:"spec"`
	Status     Status     `json:"status,omitempty"`
}

// ObjectMeta holds the metadata fields the operator reads.
type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	CreationTimestamp string            `json:"creationTimestamp,omitempty"`
	DeletionTimestamp string            `json:"deletionTimestamp,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
}

// Spec is what the user asks for.
type Spec struct {
	// Model is the Hugging Face model ID vLLM loads.
	Model string `json:"model"`
	// ServedName is the model name clients and the gateway use. Defaults to
	// the last part of Model, lowercased.
	ServedName string `json:"servedName,omitempty"`
	// Image is the vLLM image. Pin the version you have load-tested.
	Image string `json:"image,omitempty"`
	// GPUs per replica. More than one shards the model with tensor parallelism.
	GPUs int `json:"gpus,omitempty"`
	// MaxModelLen is the context length, which decides how much KV cache fits.
	MaxModelLen int `json:"maxModelLen,omitempty"`
	// MaxNumSeqs is how many sequences one replica batches at once.
	MaxNumSeqs int `json:"maxNumSeqs,omitempty"`
	// NodePool is the Karpenter NodePool to schedule on.
	NodePool string `json:"nodePool,omitempty"`
	// HFTokenSecret names a Secret with a "token" key, for gated models.
	HFTokenSecret string `json:"hfTokenSecret,omitempty"`

	Scaling Scaling  `json:"scaling,omitempty"`
	Gateway *Gateway `json:"gateway,omitempty"`
	Cost    Cost     `json:"cost,omitempty"`
}

// Scaling configures the KEDA ScaledObject.
type Scaling struct {
	MinReplicas *int `json:"minReplicas,omitempty"`
	MaxReplicas int  `json:"maxReplicas,omitempty"`
	// TargetQueueDepth is running plus waiting requests per replica.
	// Defaults to 40% of MaxNumSeqs.
	TargetQueueDepth int `json:"targetQueueDepth,omitempty"`
	// ActivationRequestsPerMinute of gateway demand wakes the pool from zero.
	ActivationRequestsPerMinute int `json:"activationRequestsPerMinute,omitempty"`
	// CooldownSeconds below activation before scaling to zero.
	CooldownSeconds int `json:"cooldownSeconds,omitempty"`
}

// Gateway adds the model to llm-gateway.
type Gateway struct {
	// Aliases clients call, such as "chat-default". This model is tried first.
	Aliases []string `json:"aliases"`
	// Fallback targets, tried in order when this model is scaled to zero,
	// warming up or failing. Providers must exist in the gateway's base config.
	Fallback []Target `json:"fallback,omitempty"`
	// TimeoutSeconds before the gateway gives up on this model.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// Target is a provider and model in the gateway's config.
type Target struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Cost feeds the cost rules and the budget alert.
type Cost struct {
	// GPUHourlyUSD is what one GPU costs per hour, from your bill.
	GPUHourlyUSD float64 `json:"gpuHourlyUSD,omitempty"`
	// MonthlyBudgetUSD alerts when a day's average spend, projected over a
	// month, goes over it. Zero turns the alert off.
	MonthlyBudgetUSD float64 `json:"monthlyBudgetUSD,omitempty"`
}

// Status is what the operator reports.
type Status struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Replicas           int         `json:"replicas"`
	ReadyReplicas      int         `json:"readyReplicas"`
	Endpoint           string      `json:"endpoint,omitempty"`
	GatewayProvider    string      `json:"gatewayProvider,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

// Condition follows the Kubernetes metav1.Condition shape.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"` // "True", "False" or "Unknown"
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

// Condition types.
const (
	CondReady       = "Ready"       // everything was applied
	CondServing     = "Serving"     // at least one replica is ready
	CondAutoscaling = "Autoscaling" // KEDA is installed and the ScaledObject applied
	CondMonitoring  = "Monitoring"  // Prometheus Operator is installed and rules applied
	CondGateway     = "GatewayRoute"
)

// Key is namespace/name.
func (d *LLMDeployment) Key() string { return d.Metadata.Namespace + "/" + d.Metadata.Name }

// Decode parses an object from the API server.
func Decode(raw []byte) (*LLMDeployment, error) {
	var d LLMDeployment
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("decode %s: %w", Kind, err)
	}
	return &d, nil
}

// Defaulted returns a copy of the spec with every default filled in.
func (s Spec) Defaulted() Spec {
	if s.ServedName == "" {
		parts := strings.Split(s.Model, "/")
		s.ServedName = strings.ToLower(parts[len(parts)-1])
	}
	if s.Image == "" {
		s.Image = DefaultImage
	}
	if s.GPUs == 0 {
		s.GPUs = 1
	}
	if s.MaxModelLen == 0 {
		s.MaxModelLen = 8192
	}
	if s.MaxNumSeqs == 0 {
		s.MaxNumSeqs = 64
	}
	if s.NodePool == "" {
		s.NodePool = "gpu"
	}
	if s.Scaling.MinReplicas == nil {
		zero := 0
		s.Scaling.MinReplicas = &zero
	}
	if s.Scaling.MaxReplicas == 0 {
		s.Scaling.MaxReplicas = 4
	}
	if s.Scaling.TargetQueueDepth == 0 {
		s.Scaling.TargetQueueDepth = max(1, s.MaxNumSeqs*4/10)
	}
	if s.Scaling.ActivationRequestsPerMinute == 0 {
		s.Scaling.ActivationRequestsPerMinute = 3
	}
	if s.Scaling.CooldownSeconds == 0 {
		s.Scaling.CooldownSeconds = 600
	}
	if s.Gateway != nil {
		g := *s.Gateway
		if g.TimeoutSeconds == 0 {
			g.TimeoutSeconds = 30
		}
		g.Aliases = append([]string(nil), g.Aliases...)
		g.Fallback = append([]Target(nil), g.Fallback...)
		s.Gateway = &g
	}
	if s.Cost.GPUHourlyUSD == 0 {
		s.Cost.GPUHourlyUSD = 1
	}
	return s
}

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	alias    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	model    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9._-]+)?$`)
)

// Validate checks a defaulted spec. The CRD's schema rejects most of these
// at admission; this catches the rest and protects against an old CRD.
func (s Spec) Validate() []string {
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if !model.MatchString(s.Model) {
		bad("model %q is not a Hugging Face model ID like org/name", s.Model)
	}
	if !alias.MatchString(s.ServedName) {
		bad("servedName %q must be 1-63 letters, digits, '.', '_' or '-'", s.ServedName)
	}
	if s.GPUs < 1 || s.GPUs > 8 {
		bad("gpus must be 1 to 8, got %d", s.GPUs)
	}
	if s.MaxNumSeqs < 1 {
		bad("maxNumSeqs must be at least 1")
	}
	if s.NodePool != "" && !dnsLabel.MatchString(s.NodePool) {
		bad("nodePool %q is not a valid name", s.NodePool)
	}
	sc := s.Scaling
	if *sc.MinReplicas < 0 || sc.MaxReplicas < 1 || *sc.MinReplicas > sc.MaxReplicas {
		bad("scaling needs 0 <= minReplicas <= maxReplicas and maxReplicas >= 1, got %d and %d", *sc.MinReplicas, sc.MaxReplicas)
	}
	if sc.TargetQueueDepth < 1 {
		bad("scaling.targetQueueDepth must be at least 1")
	}
	if s.Gateway != nil {
		if len(s.Gateway.Aliases) == 0 {
			bad("gateway.aliases needs at least one alias")
		}
		seen := map[string]bool{}
		for _, a := range s.Gateway.Aliases {
			if !alias.MatchString(a) {
				bad("gateway alias %q must be 1-63 letters, digits, '.', '_' or '-'", a)
			}
			if seen[a] {
				bad("gateway alias %q is listed twice", a)
			}
			seen[a] = true
		}
		for _, t := range s.Gateway.Fallback {
			if t.Provider == "" || t.Model == "" {
				bad("every gateway fallback needs a provider and a model")
			}
		}
	}
	if s.Cost.GPUHourlyUSD < 0 || s.Cost.MonthlyBudgetUSD < 0 {
		bad("cost values cannot be negative")
	}
	return errs
}
