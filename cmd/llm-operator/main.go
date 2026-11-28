// Command llm-operator reconciles LLMDeployment resources: one model each,
// served by vLLM, scaled by KEDA, watched by Prometheus and routed through
// llm-gateway.
//
//	llm-operator -gateway-base-config llm-gateway/llm-gateway-base \
//	             -gateway-config llm-gateway/llm-gateway-config \
//	             -gateway-deployment llm-gateway/llm-gateway
//
// Run outside a cluster against `kubectl proxy` with -kube-api http://127.0.0.1:8001.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sillykea/llm-operator/internal/api"
	"github.com/sillykea/llm-operator/internal/controller"
	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/leader"
	"github.com/sillykea/llm-operator/internal/metrics"
	"github.com/sillykea/llm-operator/internal/render"
)

var version = "dev"

func main() {
	var (
		printCRD    = flag.Bool("print-crd", false, "print the CustomResourceDefinition and exit")
		kubeAPI     = flag.String("kube-api", "", "API server URL, such as a kubectl proxy; default: in-cluster")
		namespace   = flag.String("namespace", envOr("POD_NAMESPACE", "llm-operator"), "namespace for the leader lease")
		prometheus  = flag.String("prometheus-url", "http://monitoring-kube-prometheus-prometheus.monitoring.svc:9090", "Prometheus that KEDA queries")
		gwBase      = flag.String("gateway-base-config", "", "namespace/name of the ConfigMap holding the gateway's base config")
		gwOut       = flag.String("gateway-config", "", "namespace/name of the ConfigMap to write the merged gateway config to")
		gwDep       = flag.String("gateway-deployment", "", "namespace/name of the gateway Deployment to roll when its config changes")
		workers     = flag.Int("workers", 2, "concurrent reconciles")
		addr        = flag.String("metrics-addr", ":8080", "address for /metrics, /healthz and /readyz")
		leaderElect = flag.Bool("leader-elect", true, "run one active replica, elected with a Lease")
		leaseName   = flag.String("lease-name", "llm-operator", "name of the leader Lease")
	)
	flag.Parse()

	if *printCRD {
		fmt.Print(api.YAML(api.CRD()))
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log, *kubeAPI, *namespace, *prometheus, *gwBase, *gwOut, *gwDep, *workers, *addr, *leaderElect, *leaseName); err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, kubeAPI, namespace, prometheus, gwBase, gwOut, gwDep string, workers int, addr string, elect bool, leaseName string) error {
	var gw controller.GatewayOptions
	var err error
	if gw.Base, err = controller.ParseRef(gwBase); err != nil {
		return fmt.Errorf("-gateway-base-config: %w", err)
	}
	if gw.Output, err = controller.ParseRef(gwOut); err != nil {
		return fmt.Errorf("-gateway-config: %w", err)
	}
	if gw.Deployment, err = controller.ParseRef(gwDep); err != nil {
		return fmt.Errorf("-gateway-deployment: %w", err)
	}
	if (gwBase == "") != (gwOut == "") {
		return errors.New("-gateway-base-config and -gateway-config go together")
	}

	var client *kube.Client
	if kubeAPI != "" {
		client = kube.New(kubeAPI, nil)
	} else if client, err = kube.InCluster(); err != nil {
		return err
	}

	reg := metrics.New()
	reg.Set("llm_operator_build_info", metrics.Labels{"version": version}, 1)
	ctrl := controller.New(client, controller.Options{
		Render:  render.Options{PrometheusURL: prometheus},
		Gateway: gw,
		Workers: workers,
	}, log, reg)

	var leading atomic.Bool
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", reg.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		// A standby replica is ready to take over; the leader is ready once
		// it has listed everything.
		if leading.Load() && !ctrl.Synced() {
			http.Error(w, "caches not synced", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server", "err", err)
		}
	}()
	defer srv.Close()

	log.Info("starting", "version", version, "gateway_sync", gw.Base.Name != "", "leader_election", elect)

	if !elect {
		leading.Store(true)
		ctrl.Run(ctx)
		return nil
	}
	host, _ := os.Hostname()
	e := &leader.Elector{
		Client: client, Namespace: namespace, Name: leaseName, Identity: host, Log: log,
		OnChange: func(l bool) {
			leading.Store(l)
			reg.Set("llm_operator_leader", nil, map[bool]float64{true: 1, false: 0}[l])
		},
	}
	err = e.Run(ctx, ctrl.Run)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
