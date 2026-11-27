package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/kube/kubetest"
)

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func get(url string) (int, string) {
	resp, err := http.Get(url)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The binary end to end: elect itself, sync, serve probes and metrics,
// reconcile a model, and shut down cleanly on cancel.
func TestRun(t *testing.T) {
	srv := kubetest.New(kube.LLMDeployments, kube.Deployments, kube.Services, kube.PDBs, kube.ConfigMaps, kube.Leases)
	defer srv.Close()
	addr := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), srv.URL, "ops", "http://prom", "", "", "", 1, addr, true, "llm-operator")
	}()

	waitFor(t, "ready", func() bool { code, _ := get("http://" + addr + "/readyz"); return code == 200 })
	srv.Put(kube.LLMDeployments, kube.Object{
		"apiVersion": "llm.sillykea.dev/v1alpha1", "kind": "LLMDeployment",
		"metadata": kube.Object{"name": "llama", "namespace": "inference"},
		"spec":     kube.Object{"model": "meta-llama/Llama-3.1-8B-Instruct"},
	})
	waitFor(t, "the model's Deployment", func() bool { return srv.Get(kube.Deployments, "inference", "llama") != nil })

	_, body := get("http://" + addr + "/metrics")
	for _, want := range []string{"llm_operator_leader 1", `llm_operator_reconciles_total{result="ok"}`, "llm_operator_build_info"} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q", want)
		}
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("run returned %v on shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
	lease := srv.Get(kube.Leases, "ops", "llm-operator")
	if h, _ := lease["spec"].(kube.Object)["holderIdentity"].(string); h != "" {
		t.Errorf("lease still held by %q after shutdown", h)
	}
}

func TestFlagsMustComeInPairs(t *testing.T) {
	err := run(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), "http://x", "ops", "", "gw/base", "", "", 1, "127.0.0.1:0", false, "l")
	if err == nil || !strings.Contains(err.Error(), "go together") {
		t.Fatalf("got %v", err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
