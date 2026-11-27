package api

// CRD returns the CustomResourceDefinition. `make crd` writes it to
// config/crd/llmdeployments.yaml, and TestCRDFileIsUpToDate fails if the
// file and this function disagree.
func CRD() Map {
	return Map{
		{"apiVersion", "apiextensions.k8s.io/v1"},
		{"kind", "CustomResourceDefinition"},
		{"metadata", Map{{"name", Plural + "." + Group}}},
		{"spec", Map{
			{"group", Group},
			{"scope", "Namespaced"},
			{"names", Map{
				{"kind", Kind},
				{"listKind", Kind + "List"},
				{"plural", Plural},
				{"singular", Singular},
				{"shortNames", []string{"llmd"}},
				{"categories", []string{"llm"}},
			}},
			{"versions", []any{Map{
				{"name", Version},
				{"served", true},
				{"storage", true},
				{"subresources", Map{{"status", Map{}}}},
				{"additionalPrinterColumns", []any{
					column("Model", ".spec.model", "string"),
					column("Ready", `.status.conditions[?(@.type=="Ready")].status`, "string"),
					column("Serving", `.status.conditions[?(@.type=="Serving")].reason`, "string"),
					column("Replicas", ".status.readyReplicas", "integer"),
					column("Age", ".metadata.creationTimestamp", "date"),
				}},
				{"schema", Map{{"openAPIV3Schema", Schema()}}},
			}}},
		}},
	}
}

func column(name, path, typ string) Map {
	return Map{{"name", name}, {"type", typ}, {"jsonPath", path}}
}

// Schema is the OpenAPI schema of the resource.
func Schema() Map {
	return Map{
		{"type", "object"},
		{"description", "LLMDeployment serves one model with vLLM on GPU nodes, scaled by KEDA, monitored by Prometheus and routed through llm-gateway."},
		{"required", []string{"spec"}},
		{"properties", Map{
			{"apiVersion", Map{{"type", "string"}}},
			{"kind", Map{{"type", "string"}}},
			{"metadata", Map{{"type", "object"}}},
			{"spec", specSchema()},
			{"status", statusSchema()},
		}},
	}
}

func str(desc string, extra ...KV) Map {
	m := Map{{"type", "string"}, {"description", desc}}
	return append(m, extra...)
}

func integer(desc string, min, max int) Map {
	m := Map{{"type", "integer"}, {"description", desc}, {"minimum", min}}
	if max > 0 {
		m = append(m, KV{"maximum", max})
	}
	return m
}

func number(desc string) Map {
	return Map{{"type", "number"}, {"description", desc}, {"minimum", 0}}
}

func specSchema() Map {
	return Map{
		{"type", "object"},
		{"required", []string{"model"}},
		{"properties", Map{
			{"model", str("Hugging Face model ID vLLM loads, such as meta-llama/Llama-3.1-8B-Instruct.",
				KV{"pattern", `^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9._-]+)?$`})},
			{"servedName", str("Model name clients and the gateway use. Defaults to the last part of model, lowercased.",
				KV{"pattern", `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`})},
			{"image", str("vLLM image. Defaults to " + DefaultImage + ".")},
			{"gpus", integer("GPUs per replica. More than one shards the model with tensor parallelism. Default 1.", 1, 8)},
			{"maxModelLen", integer("Context length in tokens. Default 8192.", 256, 0)},
			{"maxNumSeqs", integer("Sequences one replica batches at once. Default 64.", 1, 1024)},
			{"nodePool", str("Karpenter NodePool to schedule on. Default gpu.")},
			{"hfTokenSecret", str("Secret with a token key, for gated models.")},
			{"scaling", Map{
				{"type", "object"},
				{"description", "KEDA scaling. Without KEDA installed the pool runs max(minReplicas, 1) replicas."},
				{"properties", Map{
					{"minReplicas", integer("Default 0: scale to zero when idle.", 0, 0)},
					{"maxReplicas", integer("Default 4.", 1, 64)},
					{"targetQueueDepth", integer("Running plus waiting requests per replica. Default 40% of maxNumSeqs.", 1, 0)},
					{"activationRequestsPerMinute", integer("Gateway demand that wakes the pool from zero. Default 3.", 1, 0)},
					{"cooldownSeconds", integer("Time below activation before scaling to zero. Default 600.", 0, 0)},
				}},
				{"x-kubernetes-validations", []any{Map{
					{"rule", "!has(self.minReplicas) || !has(self.maxReplicas) || self.minReplicas <= self.maxReplicas"},
					{"message", "minReplicas must not be more than maxReplicas"},
				}}},
			}},
			{"gateway", Map{
				{"type", "object"},
				{"description", "Adds this model to llm-gateway, first in each alias."},
				{"required", []string{"aliases"}},
				{"properties", Map{
					{"aliases", Map{
						{"type", "array"},
						{"description", "Aliases clients call, such as chat-default."},
						{"minItems", 1},
						{"x-kubernetes-list-type", "set"},
						{"items", Map{{"type", "string"}, {"pattern", `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`}}},
					}},
					{"fallback", Map{
						{"type", "array"},
						{"description", "Targets tried in order while this model is scaled to zero, warming or failing."},
						{"items", Map{
							{"type", "object"},
							{"required", []string{"provider", "model"}},
							{"properties", Map{
								{"provider", Map{{"type", "string"}, {"minLength", 1}}},
								{"model", Map{{"type", "string"}, {"minLength", 1}}},
							}},
						}},
					}},
					{"timeoutSeconds", integer("Gateway timeout for this model. Default 30.", 1, 600)},
				}},
			}},
			{"cost", Map{
				{"type", "object"},
				{"properties", Map{
					{"gpuHourlyUSD", number("Price of one GPU per hour, from your bill. Default 1.")},
					{"monthlyBudgetUSD", number("Alert when a day's average GPU spend, projected over a month, is above this. 0 turns it off.")},
				}},
			}},
		}},
	}
}

func statusSchema() Map {
	return Map{
		{"type", "object"},
		{"properties", Map{
			{"observedGeneration", Map{{"type", "integer"}}},
			{"replicas", Map{{"type", "integer"}}},
			{"readyReplicas", Map{{"type", "integer"}}},
			{"endpoint", Map{{"type", "string"}}},
			{"gatewayProvider", Map{{"type", "string"}}},
			{"conditions", Map{
				{"type", "array"},
				{"x-kubernetes-list-type", "map"},
				{"x-kubernetes-list-map-keys", []string{"type"}},
				{"items", Map{
					{"type", "object"},
					{"required", []string{"type", "status", "reason", "message", "lastTransitionTime"}},
					{"properties", Map{
						{"type", Map{{"type", "string"}}},
						{"status", Map{{"type", "string"}, {"enum", []string{"True", "False", "Unknown"}}}},
						{"reason", Map{{"type", "string"}}},
						{"message", Map{{"type", "string"}}},
						{"observedGeneration", Map{{"type", "integer"}}},
						{"lastTransitionTime", Map{{"type", "string"}, {"format", "date-time"}}},
					}},
				}},
			}},
		}},
	}
}
