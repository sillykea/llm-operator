package controller

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sillykea/llm-operator/internal/api"
	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/kube/kubetest"
	"github.com/sillykea/llm-operator/internal/metrics"
	"github.com/sillykea/llm-operator/internal/render"
)

const baseConfig = `{"listen":":8080","providers":[{"name":"openai","type":"openai","base_url":"https://api.openai.com","api_key_env":"OPENAI_API_KEY"}],"models":{},"pii":{"mode":"route_local"}}`

var allResources = []kube.Resource{kube.LLMDeployments, kube.Deployments, kube.Services, kube.ConfigMaps, kube.PDBs}

func setup(t *testing.T, extra ...kube.Resource) (*kubetest.Server, *Controller) {
	t.Helper()
	srv := kubetest.New(append(allResources, extra...)...)
	t.Cleanup(srv.Close)
	srv.Put(kube.ConfigMaps, kube.Object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": kube.Object{"name": "gateway-base", "namespace": "gw"},
		"data":     kube.Object{"gateway.json": baseConfig}})
	srv.Put(kube.Deployments, kube.Object{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": kube.Object{"name": "llm-gateway", "namespace": "gw"},
		"spec":     kube.Object{"replicas": float64(2)}})
	c := New(srv.Client(), Options{
		Render: render.Options{PrometheusURL: "http://prom:9090"},
		Gateway: GatewayOptions{
			Base:       Ref{"gw", "gateway-base"},
			Output:     Ref{"gw", "gateway-config"},
			Deployment: Ref{"gw", "llm-gateway"},
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New())
	return srv, c
}

func llmd(name, created string, spec kube.Object) kube.Object {
	return kube.Object{
		"apiVersion": "llm.sillykea.dev/v1alpha1", "kind": "LLMDeployment",
		"metadata": kube.Object{"name": name, "namespace": "inference", "creationTimestamp": created},
		"spec":     spec,
	}
}

func llama(aliases ...any) kube.Object {
	s := kube.Object{"model": "meta-llama/Llama-3.1-8B-Instruct"}
	if len(aliases) > 0 {
		s["gateway"] = kube.Object{"aliases": aliases,
			"fallback": []any{kube.Object{"provider": "openai", "model": "gpt-4o-mini"}}}
	}
	return s
}

func status(t *testing.T, srv *kubetest.Server, name string) api.Status {
	t.Helper()
	o := srv.Get(kube.LLMDeployments, "inference", name)
	b, _ := json.Marshal(o)
	d, err := api.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return d.Status
}

func cond(st api.Status, typ string) api.Condition {
	for _, c := range st.Conditions {
		if c.Type == typ {
			return c
		}
	}
	return api.Condition{}
}

func reconcile(t *testing.T, c *Controller, key string) {
	t.Helper()
	if err := c.Reconcile(context.Background(), key); err != nil {
		t.Fatalf("reconcile %s: %v", key, err)
	}
}

func TestFullClusterCreatesEverythingAndRoutesTheGateway(t *testing.T) {
	srv, c := setup(t, kube.ScaledObjects, kube.ServiceMonitors, kube.PrometheusRules)
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama("chat-default")))

	reconcile(t, c, "inference/llama")
	for _, r := range []kube.Resource{kube.Deployments, kube.Services, kube.PDBs, kube.ScaledObjects, kube.ServiceMonitors, kube.PrometheusRules} {
		if srv.Get(r, "inference", "llama") == nil {
			t.Errorf("no %s", r.Kind)
		}
	}
	if _, ok := srv.Get(kube.Deployments, "inference", "llama")["spec"].(kube.Object)["replicas"]; ok {
		t.Error("with KEDA the operator must leave replicas to the HPA")
	}

	st := status(t, srv, "llama")
	for typ, want := range map[string]string{api.CondReady: "True", api.CondAutoscaling: "True", api.CondMonitoring: "True", api.CondGateway: "True"} {
		if got := cond(st, typ); got.Status != want {
			t.Errorf("%s = %s (%s: %s), want %s", typ, got.Status, got.Reason, got.Message, want)
		}
	}
	if r := cond(st, api.CondServing).Reason; r != "ScaledToZero" {
		t.Errorf("Serving reason %q, want ScaledToZero", r)
	}
	if st.Endpoint != "http://llama.inference.svc:8000" || st.GatewayProvider != "inference-llama" || st.ObservedGeneration != 1 {
		t.Errorf("status %+v", st)
	}

	reconcile(t, c, gatewayKey)
	out := srv.Get(kube.ConfigMaps, "gw", "gateway-config")
	if out == nil {
		t.Fatal("no gateway config written")
	}
	cfg := out["data"].(kube.Object)["gateway.json"].(string)
	if !strings.Contains(cfg, `"name": "inference-llama"`) || !strings.Contains(cfg, `"chat-default"`) {
		t.Errorf("gateway config:\n%s", cfg)
	}
	hash := out["metadata"].(kube.Object)["annotations"].(kube.Object)[HashAnnotation]
	gw := srv.Get(kube.Deployments, "gw", "llm-gateway")
	ann := gw["spec"].(kube.Object)["template"].(kube.Object)["metadata"].(kube.Object)["annotations"].(kube.Object)
	if ann[HashAnnotation] != hash || hash == "" {
		t.Errorf("gateway pod template hash %v, config hash %v", ann[HashAnnotation], hash)
	}
	if kube.Int(gw, "spec", "replicas") != 2 {
		t.Error("rolling the gateway must not touch its other fields")
	}
}

func TestWithoutKEDAOrPrometheusTheModelStillRuns(t *testing.T) {
	srv, c := setup(t)
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama()))
	reconcile(t, c, "inference/llama")

	dep := srv.Get(kube.Deployments, "inference", "llama")
	if kube.Int(dep, "spec", "replicas") != 1 {
		t.Errorf("replicas %d, want 1 without KEDA", kube.Int(dep, "spec", "replicas"))
	}
	st := status(t, srv, "llama")
	if c := cond(st, api.CondAutoscaling); c.Status != "False" || c.Reason != "KEDANotInstalled" {
		t.Errorf("Autoscaling %+v", c)
	}
	if c := cond(st, api.CondMonitoring); c.Reason != "PrometheusOperatorNotInstalled" {
		t.Errorf("Monitoring %+v", c)
	}
	if c := cond(st, api.CondGateway); c.Type != "" {
		t.Errorf("no gateway requested, but got condition %+v", c)
	}
	if cond(st, api.CondReady).Status != "True" {
		t.Error("a cluster without KEDA is a supported setup, not a failure")
	}
}

func TestKEDAInstalledLaterIsPickedUp(t *testing.T) {
	srv, c := setup(t)
	c.opt.CapsTTL = time.Minute
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama()))
	reconcile(t, c, "inference/llama")

	srv.Serve(kube.ScaledObjects)
	now = now.Add(2 * time.Minute)
	reconcile(t, c, "inference/llama")
	if srv.Get(kube.ScaledObjects, "inference", "llama") == nil {
		t.Fatal("no ScaledObject after KEDA was installed")
	}
}

func TestInvalidSpecIsReportedNotApplied(t *testing.T) {
	srv, c := setup(t)
	srv.Put(kube.LLMDeployments, llmd("bad", "2026-11-01T00:00:00Z", kube.Object{
		"model": "meta-llama/Llama-3.1-8B-Instruct", "scaling": kube.Object{"minReplicas": 5, "maxReplicas": 2}}))
	reconcile(t, c, "inference/bad")
	if srv.Get(kube.Deployments, "inference", "bad") != nil {
		t.Error("applied objects for an invalid spec")
	}
	if c := cond(status(t, srv, "bad"), api.CondReady); c.Status != "False" || c.Reason != "InvalidSpec" || !strings.Contains(c.Message, "minReplicas") {
		t.Errorf("Ready %+v", c)
	}
}

func TestUnchangedStatusIsNotRewritten(t *testing.T) {
	srv, c := setup(t, kube.ScaledObjects)
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama()))
	reconcile(t, c, "inference/llama")
	before := kube.ResourceVersion(srv.Get(kube.LLMDeployments, "inference", "llama"))
	reconcile(t, c, "inference/llama")
	reconcile(t, c, "inference/llama")
	if after := kube.ResourceVersion(srv.Get(kube.LLMDeployments, "inference", "llama")); after != before {
		t.Fatalf("status rewritten with nothing changed (%s -> %s): that loops forever through the watch", before, after)
	}
}

func TestReadyReplicasFlipServing(t *testing.T) {
	srv, c := setup(t, kube.ScaledObjects)
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama()))
	reconcile(t, c, "inference/llama")
	first := cond(status(t, srv, "llama"), api.CondServing)

	srv.SetStatus(kube.Deployments, "inference", "llama", kube.Object{"replicas": 2, "readyReplicas": 1})
	c.now = func() time.Time { return time.Now().Add(time.Hour) }
	reconcile(t, c, "inference/llama")
	st := status(t, srv, "llama")
	got := cond(st, api.CondServing)
	if got.Status != "True" || got.Message != "1 of 2 replicas ready" || st.ReadyReplicas != 1 {
		t.Fatalf("Serving %+v, status %+v", got, st)
	}
	if got.LastTransitionTime == first.LastTransitionTime {
		t.Error("transition time should move when the status flips")
	}
	if cond(st, api.CondReady).LastTransitionTime != cond(status(t, srv, "llama"), api.CondReady).LastTransitionTime {
		t.Error("an unchanged condition must keep its transition time")
	}
}

func TestOlderDeploymentKeepsAContestedAlias(t *testing.T) {
	srv, c := setup(t)
	srv.Put(kube.LLMDeployments, llmd("new", "2026-11-20T00:00:00Z", llama("chat-default")))
	srv.Put(kube.LLMDeployments, llmd("old", "2026-11-01T00:00:00Z", llama("chat-default")))
	reconcile(t, c, "inference/new")
	reconcile(t, c, "inference/old")

	if c := cond(status(t, srv, "old"), api.CondGateway); c.Status != "True" {
		t.Errorf("old: %+v", c)
	}
	nc := cond(status(t, srv, "new"), api.CondGateway)
	if nc.Status != "False" || nc.Reason != "AliasTaken" || !strings.Contains(nc.Message, "inference/old") {
		t.Errorf("new: %+v", nc)
	}
	if status(t, srv, "new").GatewayProvider != "" {
		t.Error("a rejected route must not report a provider")
	}
}

func TestRunEndToEnd(t *testing.T) {
	srv, c := setup(t, kube.ScaledObjects)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	eventually(t, "caches synced", c.Synced)
	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama("chat-default")))
	eventually(t, "the model routed through the gateway", func() bool {
		cm := srv.Get(kube.ConfigMaps, "gw", "gateway-config")
		return cm != nil && strings.Contains(cm["data"].(kube.Object)["gateway.json"].(string), "inference-llama") &&
			cond(status(t, srv, "llama"), api.CondGateway).Status == "True"
	})

	// A replica comes up: the owned-Deployment watch updates the status.
	srv.SetStatus(kube.Deployments, "inference", "llama", kube.Object{"replicas": 1, "readyReplicas": 1})
	eventually(t, "Serving after a replica is ready", func() bool {
		return cond(status(t, srv, "llama"), api.CondServing).Status == "True"
	})

	// etcd compaction: every watch gets 410 Gone and has to list again.
	srv.ExpireWatches()
	srv.Put(kube.LLMDeployments, llmd("qwen", "2026-11-02T00:00:00Z", kube.Object{"model": "Qwen/Qwen2.5-7B-Instruct"}))
	eventually(t, "a new model after the watch expired", func() bool {
		return srv.Get(kube.Deployments, "inference", "qwen") != nil
	})
	if c.metrics.Value("llm_operator_watch_restarts_total", metrics.Labels{"resource": "llmdeployments", "reason": "expired"}) == 0 {
		t.Error("expired watch not counted")
	}

	// Deleting the model removes what it owned and its gateway route.
	srv.Delete(kube.LLMDeployments, "inference", "llama")
	eventually(t, "route removed after delete", func() bool {
		cm := srv.Get(kube.ConfigMaps, "gw", "gateway-config")
		return !strings.Contains(cm["data"].(kube.Object)["gateway.json"].(string), "inference-llama")
	})
	if srv.Get(kube.Deployments, "inference", "llama") != nil {
		t.Error("owned Deployment survived its owner")
	}
}

func TestBaseConfigChangeRebuildsGatewayConfig(t *testing.T) {
	srv, c := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	srv.Put(kube.LLMDeployments, llmd("llama", "2026-11-01T00:00:00Z", llama("chat-default")))
	eventually(t, "routed", func() bool { return srv.Get(kube.ConfigMaps, "gw", "gateway-config") != nil })

	// Someone adds chat-default to the base config by hand: the route is now
	// in conflict and the condition has to say so.
	srv.Put(kube.ConfigMaps, kube.Object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": kube.Object{"name": "gateway-base", "namespace": "gw"},
		"data": kube.Object{"gateway.json": strings.Replace(baseConfig, `"models":{}`,
			`"models":{"chat-default":[{"provider":"openai","model":"gpt-4o"}]}`, 1)}})
	eventually(t, "conflict reported", func() bool {
		return cond(status(t, srv, "llama"), api.CondGateway).Reason == "AliasInBaseConfig"
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func TestParseRef(t *testing.T) {
	if r, err := ParseRef("gw/config"); err != nil || r != (Ref{"gw", "config"}) {
		t.Errorf("got %v %v", r, err)
	}
	if r, err := ParseRef(""); err != nil || r.set() {
		t.Errorf("empty: %v %v", r, err)
	}
	for _, bad := range []string{"config", "/config", "gw/"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}
