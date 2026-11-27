package kube_test

import (
	"context"
	"testing"
	"time"

	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/kube/kubetest"
)

func cm(ns, name string, labels map[string]any, data map[string]any) kube.Object {
	return kube.Object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": kube.Object{"name": name, "namespace": ns, "labels": labels},
		"data":     data,
	}
}

func TestPaths(t *testing.T) {
	cases := map[string]string{
		kube.ConfigMaps.Path("ns", "a"):       "/api/v1/namespaces/ns/configmaps/a",
		kube.Deployments.Path("ns", ""):       "/apis/apps/v1/namespaces/ns/deployments",
		kube.LLMDeployments.Path("", ""):      "/apis/llm.sillykea.dev/v1alpha1/llmdeployments",
		kube.ScaledObjects.GroupVersionPath(): "/apis/keda.sh/v1alpha1",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	if kube.ConfigMaps.APIVersion() != "v1" || kube.Deployments.APIVersion() != "apps/v1" {
		t.Error("APIVersion")
	}
}

func TestApplyGetListDelete(t *testing.T) {
	srv := kubetest.New(kube.ConfigMaps)
	defer srv.Close()
	c, ctx := srv.Client(), context.Background()

	if _, err := c.Apply(ctx, kube.ConfigMaps, cm("ns", "a", map[string]any{"team": "x"}, map[string]any{"k": "1"}), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Apply(ctx, kube.ConfigMaps, cm("ns", "b", map[string]any{"team": "y"}, nil), "test"); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, kube.ConfigMaps, "ns", "a")
	if err != nil || got["data"].(kube.Object)["k"] != "1" {
		t.Fatalf("get: %v %v", got, err)
	}
	items, rv, err := c.List(ctx, kube.ConfigMaps, "ns", "team=x")
	if err != nil || len(items) != 1 || kube.Name(items[0]) != "a" || rv == "" {
		t.Fatalf("list: %d items, rv %q, %v", len(items), rv, err)
	}
	if err := c.Delete(ctx, kube.ConfigMaps, "ns", "a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, kube.ConfigMaps, "ns", "a"); err != nil {
		t.Fatalf("deleting a missing object should not fail: %v", err)
	}
	if _, err := c.Get(ctx, kube.ConfigMaps, "ns", "a"); !kube.IsNotFound(err) {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestCreateAndUpdateUseOptimisticConcurrency(t *testing.T) {
	srv := kubetest.New(kube.Leases)
	defer srv.Close()
	c, ctx := srv.Client(), context.Background()
	lease := kube.Object{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
		"metadata": kube.Object{"name": "l"}, "spec": kube.Object{"holderIdentity": "a"}}

	created, err := c.Create(ctx, kube.Leases, "ns", lease)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(ctx, kube.Leases, "ns", lease); !kube.IsConflict(err) {
		t.Fatalf("second create: want conflict, got %v", err)
	}
	created["spec"].(kube.Object)["holderIdentity"] = "b"
	if _, err := c.Update(ctx, kube.Leases, "ns", "l", created); err != nil {
		t.Fatal(err)
	}
	// Same stale resourceVersion again: someone else won.
	if _, err := c.Update(ctx, kube.Leases, "ns", "l", created); !kube.IsConflict(err) {
		t.Fatalf("stale update: want conflict, got %v", err)
	}
}

func TestServed(t *testing.T) {
	srv := kubetest.New(kube.ConfigMaps)
	defer srv.Close()
	c, ctx := srv.Client(), context.Background()
	if ok, err := c.Served(ctx, kube.ScaledObjects); ok || err != nil {
		t.Fatalf("KEDA is not installed: got %v, %v", ok, err)
	}
	srv.Serve(kube.ScaledObjects)
	if ok, err := c.Served(ctx, kube.ScaledObjects); !ok || err != nil {
		t.Fatalf("KEDA is installed: got %v, %v", ok, err)
	}
}

func TestWatchDeliversChangesAndReportsGone(t *testing.T) {
	srv := kubetest.New(kube.ConfigMaps)
	defer srv.Close()
	c := srv.Client()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, rv, err := c.List(ctx, kube.ConfigMaps, "", "")
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan kube.Event, 10)
	done := make(chan error, 1)
	go func() { done <- c.Watch(ctx, kube.ConfigMaps, "", "", rv, events) }()

	srv.Put(kube.ConfigMaps, cm("ns", "a", nil, nil))
	if ev := <-events; ev.Type != "ADDED" || kube.Name(ev.Object) != "a" {
		t.Fatalf("got %s %s", ev.Type, kube.Name(ev.Object))
	}
	srv.Delete(kube.ConfigMaps, "ns", "a")
	if ev := <-events; ev.Type != "DELETED" {
		t.Fatalf("got %s", ev.Type)
	}

	srv.ExpireWatches()
	if err := <-done; !kube.IsGone(err) {
		t.Fatalf("want 410 Gone, got %v", err)
	}
	if err := c.Watch(ctx, kube.ConfigMaps, "", "", rv, events); !kube.IsGone(err) {
		t.Fatalf("watching from an expired resourceVersion: want 410, got %v", err)
	}
}

func TestApplyLeavesStatusAndOtherFieldsAlone(t *testing.T) {
	srv := kubetest.New(kube.Deployments)
	defer srv.Close()
	c, ctx := srv.Client(), context.Background()
	dep := func(image string) kube.Object {
		return kube.Object{"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": kube.Object{"name": "d", "namespace": "ns"},
			"spec":     kube.Object{"template": kube.Object{"spec": kube.Object{"image": image}}}}
	}
	if _, err := c.Apply(ctx, kube.Deployments, dep("v1"), "op"); err != nil {
		t.Fatal(err)
	}
	srv.SetStatus(kube.Deployments, "ns", "d", kube.Object{"readyReplicas": 2})
	// The HPA sets replicas; the operator's applies never mention it.
	o := srv.Get(kube.Deployments, "ns", "d")
	o["spec"].(kube.Object)["replicas"] = float64(3)
	srv.Put(kube.Deployments, o)

	got, err := c.Apply(ctx, kube.Deployments, dep("v2"), "op")
	if err != nil {
		t.Fatal(err)
	}
	if kube.Int(got, "spec", "replicas") != 3 || kube.Int(got, "status", "readyReplicas") != 2 {
		t.Fatalf("apply clobbered fields it does not set: %v", got)
	}
	if kube.Int(got, "metadata", "generation") != 3 {
		t.Fatalf("generation = %d, want 3 after two spec changes", kube.Int(got, "metadata", "generation"))
	}
}
