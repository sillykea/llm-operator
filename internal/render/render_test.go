package render

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sillykea/llm-operator/internal/api"
	"github.com/sillykea/llm-operator/internal/kube"
)

func sample(mutate ...func(*api.Spec)) (*api.LLMDeployment, api.Spec) {
	d := &api.LLMDeployment{
		Metadata: api.ObjectMeta{Name: "llama", Namespace: "inference", UID: "u-1"},
		Spec:     api.Spec{Model: "meta-llama/Llama-3.1-8B-Instruct"},
	}
	for _, m := range mutate {
		m(&d.Spec)
	}
	return d, d.Spec.Defaulted()
}

// roundTrip turns rendered Go values into what the API server would see.
func roundTrip(t *testing.T, o kube.Object) kube.Object {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var out kube.Object
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func container(t *testing.T, dep kube.Object) kube.Object {
	t.Helper()
	c := dep["spec"].(kube.Object)["template"].(kube.Object)["spec"].(kube.Object)["containers"].([]any)[0]
	return c.(kube.Object)
}

func TestDeploymentArgsAndResources(t *testing.T) {
	d, s := sample()
	dep := roundTrip(t, Deployment(d, s, true))
	c := container(t, dep)
	args := strings.Join(toStrings(c["args"]), " ")
	for _, want := range []string{"--model=meta-llama/Llama-3.1-8B-Instruct", "--served-model-name=llama-3.1-8b-instruct", "--max-num-seqs=64"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if strings.Contains(args, "tensor-parallel") {
		t.Error("one GPU should not set tensor parallelism")
	}
	if g := c["resources"].(kube.Object)["limits"].(kube.Object)["nvidia.com/gpu"]; g != "1" {
		t.Errorf("gpu limit %v", g)
	}
	if _, ok := dep["spec"].(kube.Object)["replicas"]; ok {
		t.Error("with KEDA the Deployment must not set replicas, or every apply fights the HPA")
	}
	if kube.Label(dep, LabelDeployment) != "llama" {
		t.Error("missing deployment label")
	}
	refs := dep["metadata"].(kube.Object)["ownerReferences"].([]any)
	if ref := refs[0].(kube.Object); ref["uid"] != "u-1" || ref["controller"] != true {
		t.Errorf("owner reference %v", ref)
	}
}

func TestTensorParallelScalesResources(t *testing.T) {
	d, s := sample(func(s *api.Spec) { s.GPUs = 4; s.HFTokenSecret = "hf" })
	c := container(t, roundTrip(t, Deployment(d, s, true)))
	if args := strings.Join(toStrings(c["args"]), " "); !strings.Contains(args, "--tensor-parallel-size=4") {
		t.Errorf("args %q", args)
	}
	res := c["resources"].(kube.Object)
	if res["limits"].(kube.Object)["nvidia.com/gpu"] != "4" || res["requests"].(kube.Object)["memory"] != "56Gi" {
		t.Errorf("resources %v", res)
	}
	env, _ := json.Marshal(c["env"])
	if !strings.Contains(string(env), `"secretKeyRef":{"key":"token","name":"hf"}`) {
		t.Errorf("HF token env %s", env)
	}
}

func TestWithoutKEDAReplicasAreFixed(t *testing.T) {
	d, s := sample()
	if r := kube.Int(roundTrip(t, Deployment(d, s, false)), "spec", "replicas"); r != 1 {
		t.Errorf("min 0 without KEDA: replicas %d, want 1", r)
	}
	d, s = sample(func(s *api.Spec) { two := 2; s.Scaling.MinReplicas = &two })
	if r := kube.Int(roundTrip(t, Deployment(d, s, false)), "spec", "replicas"); r != 2 {
		t.Errorf("replicas %d, want 2", r)
	}
}

func TestAllDependsOnCapabilities(t *testing.T) {
	d, s := sample()
	kinds := func(objs []kube.Object) string {
		var k []string
		for _, o := range objs {
			k = append(k, o["kind"].(string))
		}
		return strings.Join(k, ",")
	}
	if got := kinds(All(d, s, Capabilities{}, Options{})); got != "Deployment,Service,PodDisruptionBudget" {
		t.Errorf("bare cluster: %s", got)
	}
	if got := kinds(All(d, s, Capabilities{KEDA: true, Monitoring: true}, Options{})); got != "Deployment,Service,PodDisruptionBudget,ScaledObject,ServiceMonitor,PrometheusRule" {
		t.Errorf("full cluster: %s", got)
	}
}

func TestScaledObject(t *testing.T) {
	d, s := sample(func(s *api.Spec) {
		s.Scaling.MaxReplicas = 6
		s.Scaling.ActivationRequestsPerMinute = 6
	})
	so := roundTrip(t, ScaledObject(d, s, "http://prom:9090"))
	spec := so["spec"].(kube.Object)
	if kube.Int(so, "spec", "minReplicaCount") != 0 || kube.Int(so, "spec", "maxReplicaCount") != 6 || kube.Int(so, "spec", "cooldownPeriod") != 600 {
		t.Errorf("replica range %v", spec)
	}
	triggers := spec["triggers"].([]any)
	demand := triggers[0].(kube.Object)["metadata"].(kube.Object)
	queue := triggers[1].(kube.Object)["metadata"].(kube.Object)
	if demand["activationThreshold"] != "0.1" {
		t.Errorf("6 req/min should be 0.1 req/s, got %v", demand["activationThreshold"])
	}
	if !strings.Contains(demand["query"].(string), `provider="inference-llama"`) {
		t.Errorf("demand query %v", demand["query"])
	}
	if queue["threshold"] != "25" { // 40% of 64
		t.Errorf("queue threshold %v", queue["threshold"])
	}
	if !strings.Contains(queue["query"].(string), `namespace="inference", service="llama"`) {
		t.Errorf("queue query %v", queue["query"])
	}
}

func TestBudgetAlertOnlyWithABudget(t *testing.T) {
	has := func(rule kube.Object) bool {
		b, _ := json.Marshal(rule)
		return strings.Contains(string(b), "LLMDeploymentOverBudget")
	}
	d, s := sample()
	if has(PrometheusRule(d, s)) {
		t.Error("budget alert without a budget")
	}
	d, s = sample(func(s *api.Spec) { s.GPUs = 2; s.Cost.GPUHourlyUSD = 0.8; s.Cost.MonthlyBudgetUSD = 500 })
	r := PrometheusRule(d, s)
	if !has(r) {
		t.Fatal("no budget alert")
	}
	rules := r["spec"].(kube.Object)["groups"].([]any)[0].(kube.Object)["rules"].([]any)
	expr := rules[len(rules)-1].(kube.Object)["expr"].(string)
	if !strings.HasSuffix(expr, "* 1.6 * 730 > 500") {
		t.Errorf("budget expression should price 2 GPUs at $0.80: %s", expr)
	}
}

func TestTrimFloat(t *testing.T) {
	for in, want := range map[float64]string{0.05: "0.05", 1: "1", 1.6: "1.6", 0: "0", 0.0000001: "0"} {
		if got := trimFloat(in); got != want {
			t.Errorf("trimFloat(%v) = %q, want %q", in, got, want)
		}
	}
}

// With PROMTOOL set, every generated PromQL expression goes through
// promtool. CI sets it; locally: PROMTOOL=$(which promtool) go test ./...
func TestGeneratedPromQLParses(t *testing.T) {
	promtool := os.Getenv("PROMTOOL")
	if promtool == "" {
		t.Skip("PROMTOOL not set")
	}
	d, s := sample(func(s *api.Spec) { s.Cost.MonthlyBudgetUSD = 300 })
	rule := roundTrip(t, PrometheusRule(d, s))
	groups := rule["spec"].(kube.Object)["groups"].([]any)
	so := roundTrip(t, ScaledObject(d, s, "http://prom"))
	var extra []any
	for i, tr := range so["spec"].(kube.Object)["triggers"].([]any) {
		q := tr.(kube.Object)["metadata"].(kube.Object)["query"]
		extra = append(extra, kube.Object{"record": "keda:trigger_" + string(rune('a'+i)), "expr": q})
	}
	groups = append(groups, kube.Object{"name": "keda", "rules": extra})
	b, _ := json.Marshal(kube.Object{"groups": groups}) // JSON is YAML
	file := filepath.Join(t.TempDir(), "rules.yml")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(promtool, "check", "rules", file).CombinedOutput()
	if err != nil {
		t.Fatalf("promtool: %v\n%s", err, out)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
