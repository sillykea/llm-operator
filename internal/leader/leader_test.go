package leader

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/kube/kubetest"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func elector(srv *kubetest.Server, id string, clk *clock) *Elector {
	e := &Elector{Client: srv.Client(), Namespace: "ops", Name: "llm-operator", Identity: id,
		LeaseDuration: 15 * time.Second, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: clk.now}
	e.defaults()
	return e
}

func holder(srv *kubetest.Server) string {
	l := srv.Get(kube.Leases, "ops", "llm-operator")
	if l == nil {
		return ""
	}
	return str(l["spec"].(kube.Object)["holderIdentity"])
}

func TestFirstCandidateCreatesTheLease(t *testing.T) {
	srv := kubetest.New(kube.Leases)
	defer srv.Close()
	clk := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	a, b := elector(srv, "a", clk), elector(srv, "b", clk)
	ctx := context.Background()

	if ok, err := a.tryAcquireOrRenew(ctx); !ok || err != nil {
		t.Fatalf("a should acquire: %v %v", ok, err)
	}
	if ok, err := b.tryAcquireOrRenew(ctx); ok || err != nil {
		t.Fatalf("b must not take a live lease: %v %v", ok, err)
	}
	clk.add(5 * time.Second)
	if ok, _ := a.tryAcquireOrRenew(ctx); !ok {
		t.Fatal("a should renew")
	}
	if holder(srv) != "a" {
		t.Fatalf("holder %q", holder(srv))
	}
}

func TestTakeoverOnlyAfterExpiry(t *testing.T) {
	srv := kubetest.New(kube.Leases)
	defer srv.Close()
	clk := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	a, b := elector(srv, "a", clk), elector(srv, "b", clk)
	ctx := context.Background()
	if ok, _ := a.tryAcquireOrRenew(ctx); !ok {
		t.Fatal("a should acquire")
	}

	clk.add(14 * time.Second) // a has gone quiet, but the lease is still valid
	if ok, _ := b.tryAcquireOrRenew(ctx); ok {
		t.Fatal("b took the lease before it expired")
	}
	clk.add(2 * time.Second)
	if ok, err := b.tryAcquireOrRenew(ctx); !ok || err != nil {
		t.Fatalf("b should take an expired lease: %v %v", ok, err)
	}
	l := srv.Get(kube.Leases, "ops", "llm-operator")
	if kube.Int(l, "spec", "leaseTransitions") != 1 || holder(srv) != "b" {
		t.Fatalf("lease after takeover: %v", l["spec"])
	}
	// a comes back and must notice it is no longer leader.
	if ok, _ := a.tryAcquireOrRenew(ctx); ok {
		t.Fatal("a must not take the lease back from b")
	}
}

func TestRunLeadsAndReleasesOnShutdown(t *testing.T) {
	srv := kubetest.New(kube.Leases)
	defer srv.Close()
	e := &Elector{Client: srv.Client(), Namespace: "ops", Name: "llm-operator", Identity: "a",
		RetryPeriod: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var leading []bool
	var mu sync.Mutex
	e.OnChange = func(l bool) { mu.Lock(); leading = append(leading, l); mu.Unlock() }

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		_ = e.Run(ctx, func(lctx context.Context) {
			close(started)
			<-lctx.Done()
			close(stopped)
		})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("never started leading")
	}
	time.Sleep(50 * time.Millisecond) // a few renewals
	cancel()
	<-stopped
	time.Sleep(50 * time.Millisecond)

	if holder(srv) != "" {
		t.Fatalf("lease not released on shutdown: holder %q", holder(srv))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leading) != 2 || !leading[0] || leading[1] {
		t.Fatalf("OnChange calls %v, want [true false]", leading)
	}
}

func TestRunStopsLeadingWhenTheLeaseIsTaken(t *testing.T) {
	srv := kubetest.New(kube.Leases)
	defer srv.Close()
	e := &Elector{Client: srv.Client(), Namespace: "ops", Name: "llm-operator", Identity: "a",
		RetryPeriod: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	errc := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		errc <- e.Run(context.Background(), func(lctx context.Context) { <-lctx.Done(); close(stopped) })
	}()
	deadline := time.Now().Add(2 * time.Second)
	for holder(srv) != "a" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Someone forcibly writes themselves in, with a fresh renew time.
	l := srv.Get(kube.Leases, "ops", "llm-operator")
	spec := l["spec"].(kube.Object)
	spec["holderIdentity"] = "intruder"
	spec["renewTime"] = time.Now().UTC().Format(microTime)
	spec["leaseDurationSeconds"] = 60
	srv.Put(kube.Leases, l)

	select {
	case err := <-errc:
		if err != ErrLostLease {
			t.Fatalf("got %v, want ErrLostLease", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("kept leading after losing the lease")
	}
	<-stopped
}
