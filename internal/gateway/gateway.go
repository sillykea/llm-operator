// Package gateway builds llm-gateway's config: a base config written by a
// person, plus one provider and its aliases for every LLMDeployment that
// asks for a route. Conflicts are settled the same way every time (oldest
// resource wins) and reported per resource, never by silently overwriting.
package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sillykea/llm-operator/internal/api"
)

// Route is what one LLMDeployment contributes.
type Route struct {
	Key            string // namespace/name, for reporting
	Created        string // creationTimestamp: older routes win conflicts
	Provider       string
	BaseURL        string
	Model          string // the served model name
	Aliases        []string
	Fallback       []api.Target
	TimeoutSeconds int
}

// Outcome is whether a route made it into the config, and why not.
type Outcome struct {
	Applied bool
	Reason  string
	Message string
}

// Result is the merged config.
type Result struct {
	Config   []byte             // gateway.json
	Hash     string             // changes whenever Config does
	Outcomes map[string]Outcome // by Route.Key
}

// Merge adds routes to the base config. A route is all or nothing: if any
// alias or fallback is a problem, none of it is added, so a client never
// gets half of what the resource describes.
func Merge(base []byte, routes []Route) (Result, error) {
	var cfg map[string]any
	if err := json.Unmarshal(base, &cfg); err != nil {
		return Result{}, fmt.Errorf("base gateway config is not valid JSON: %w", err)
	}
	providers, _ := cfg["providers"].([]any)
	models, _ := cfg["models"].(map[string]any)
	if models == nil {
		models = map[string]any{}
	}

	baseProviders := map[string]bool{}
	for _, p := range providers {
		if m, ok := p.(map[string]any); ok {
			name, _ := m["name"].(string)
			baseProviders[name] = true
		}
	}
	baseAliases := map[string]bool{}
	for a := range models {
		baseAliases[a] = true
	}

	routes = append([]Route(nil), routes...)
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Created != routes[j].Created {
			return routes[i].Created < routes[j].Created
		}
		return routes[i].Key < routes[j].Key
	})

	out := Result{Outcomes: map[string]Outcome{}}
	owner := map[string]string{} // alias -> route key that holds it
	for _, r := range routes {
		if o := check(r, baseProviders, baseAliases, owner); !o.Applied {
			out.Outcomes[r.Key] = o
			continue
		}
		providers = append(providers, map[string]any{
			"name":            r.Provider,
			"type":            "openai",
			"base_url":        r.BaseURL,
			"local":           true, // on our own GPUs, so personal data may go here
			"timeout_seconds": r.TimeoutSeconds,
		})
		for _, a := range r.Aliases {
			targets := []any{map[string]any{"provider": r.Provider, "model": r.Model}}
			for _, f := range r.Fallback {
				targets = append(targets, map[string]any{"provider": f.Provider, "model": f.Model})
			}
			models[a] = targets
			owner[a] = r.Key
		}
		out.Outcomes[r.Key] = Outcome{Applied: true, Reason: "Routed",
			Message: fmt.Sprintf("aliases %s route to provider %s", strings.Join(r.Aliases, ", "), r.Provider)}
	}

	cfg["providers"] = providers
	cfg["models"] = models
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return Result{}, err
	}
	out.Config = append(b, '\n')
	sum := sha256.Sum256(out.Config)
	out.Hash = hex.EncodeToString(sum[:8])
	return out, nil
}

func check(r Route, baseProviders, baseAliases map[string]bool, owner map[string]string) Outcome {
	if baseProviders[r.Provider] {
		return Outcome{Reason: "ProviderNameTaken",
			Message: fmt.Sprintf("the base config already has a provider called %q", r.Provider)}
	}
	for _, f := range r.Fallback {
		if !baseProviders[f.Provider] {
			return Outcome{Reason: "UnknownFallbackProvider",
				Message: fmt.Sprintf("fallback provider %q is not in the gateway's base config", f.Provider)}
		}
	}
	for _, a := range r.Aliases {
		if baseAliases[a] {
			return Outcome{Reason: "AliasInBaseConfig",
				Message: fmt.Sprintf("alias %q is defined in the base config; remove it there to let this model own it", a)}
		}
		if other, taken := owner[a]; taken {
			return Outcome{Reason: "AliasTaken",
				Message: fmt.Sprintf("alias %q already routes to %s, which is older", a, other)}
		}
	}
	return Outcome{Applied: true}
}
