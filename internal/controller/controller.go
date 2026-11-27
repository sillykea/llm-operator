// Package controller runs the reconcile loop: watch LLMDeployments and the
// Deployments the operator created, queue the keys that changed, and for
// each one apply what render produces, report status, and rebuild the
// gateway's config.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sillykea/llm-operator/internal/api"
	"github.com/sillykea/llm-operator/internal/gateway"
	"github.com/sillykea/llm-operator/internal/kube"
	"github.com/sillykea/llm-operator/internal/metrics"
	"github.com/sillykea/llm-operator/internal/render"
)

// FieldManager is the server-side apply field manager for owned objects.
const FieldManager = "llm-operator"

// gatewayKey is the queue key of the gateway config, which depends on every
// LLMDeployment at once. It cannot clash with namespace/name.
const gatewayKey = "\x00gateway"

// HashAnnotation goes on the gateway's pod template; changing it rolls the
// gateway onto the new config.
const HashAnnotation = api.Group + "/gateway-config-hash"

// Ref names an object as namespace/name.
type Ref struct{ Namespace, Name string }

// ParseRef parses namespace/name. An empty string is the zero Ref.
func ParseRef(s string) (Ref, error) {
	if s == "" {
		return Ref{}, nil
	}
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" {
		return Ref{}, fmt.Errorf("%q is not namespace/name", s)
	}
	return Ref{ns, name}, nil
}

func (r Ref) set() bool { return r.Name != "" }

// GatewayOptions say where the gateway's config comes from and goes to.
// Leave Base and Output empty to manage no gateway config.
type GatewayOptions struct {
	Base       Ref    // ConfigMap a person writes: keys, hosted providers, limits
	Output     Ref    // ConfigMap the operator writes and the gateway mounts
	Deployment Ref    // the gateway's Deployment, rolled when the config changes
	Key        string // data key holding the JSON, default gateway.json
}

// Options configure the controller.
type Options struct {
	Render  render.Options
	Gateway GatewayOptions
	Workers int
	Resync  time.Duration // relist everything this often, as a safety net
	CapsTTL time.Duration // how long to trust the KEDA/Prometheus Operator check
}

// Controller reconciles LLMDeployments.
type Controller struct {
	client  *kube.Client
	opt     Options
	log     *slog.Logger
	metrics *metrics.Registry
	queue   *Queue
	now     func() time.Time

	capsMu   sync.Mutex
	caps     render.Capabilities
	capsTime time.Time

	gatewayMu   sync.Mutex
	gatewayHash string

	synced  atomic.Int32 // sources that finished their first list
	sources int          // set once in New
}

// New builds a controller.
func New(c *kube.Client, opt Options, log *slog.Logger, m *metrics.Registry) *Controller {
	if opt.Workers <= 0 {
		opt.Workers = 2
	}
	if opt.Resync <= 0 {
		opt.Resync = 10 * time.Minute
	}
	if opt.CapsTTL <= 0 {
		opt.CapsTTL = 5 * time.Minute
	}
	if opt.Gateway.Key == "" {
		opt.Gateway.Key = "gateway.json"
	}
	m.Help("llm_operator_reconciles_total", "Reconciles by result.")
	m.Help("llm_operator_reconcile_duration_seconds", "Time spent in one reconcile.")
	m.Help("llm_operator_queue_depth", "Keys waiting to be reconciled.")
	m.Help("llm_operator_watch_restarts_total", "Watches restarted, by resource and reason.")
	m.Help("llm_operator_gateway_syncs_total", "Gateway config syncs by result.")
	ctrl := &Controller{client: c, opt: opt, log: log, metrics: m, queue: NewQueue(), now: time.Now}
	ctrl.sources = len(ctrl.sourceList())
	return ctrl
}

// Synced reports whether every watch has completed its first list, which
// is when the operator has seen the whole cluster and is ready.
func (c *Controller) Synced() bool { return c.sources > 0 && int(c.synced.Load()) >= c.sources }

type source struct {
	resource  kube.Resource
	namespace string
	selector  string
	keys      func(kube.Object) []string
}

func (c *Controller) sourceList() []source {
	srcs := []source{
		{resource: kube.LLMDeployments, keys: func(o kube.Object) []string {
			return []string{kube.Namespace(o) + "/" + kube.Name(o)}
		}},
		// Owned Deployments: a replica becoming ready changes the status.
		{resource: kube.Deployments, selector: render.LabelManagedBy + "=" + render.ManagerName,
			keys: func(o kube.Object) []string {
				if owner := kube.Label(o, render.LabelDeployment); owner != "" {
					return []string{kube.Namespace(o) + "/" + owner}
				}
				return nil
			}},
	}
	if g := c.opt.Gateway; g.Base.set() && g.Output.set() {
		srcs = append(srcs, source{resource: kube.ConfigMaps, namespace: g.Base.Namespace,
			keys: func(o kube.Object) []string {
				if kube.Name(o) == g.Base.Name {
					return []string{gatewayKey}
				}
				return nil
			}})
	}
	return srcs
}

// Run watches and reconciles until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	srcs := c.sourceList()
	var wg sync.WaitGroup
	for _, s := range srcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.watch(ctx, s)
		}()
	}
	for i := 0; i < c.opt.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c.processNext(ctx) {
			}
		}()
	}
	<-ctx.Done()
	c.queue.ShutDown()
	wg.Wait()
}

// watch lists, queues everything, then follows changes. It lists again
// when the watch expires (410), on errors with backoff, and every Resync.
func (c *Controller) watch(ctx context.Context, s source) {
	first := true
	backoff := time.Second
	for ctx.Err() == nil {
		items, rv, err := c.client.List(ctx, s.resource, s.namespace, s.selector)
		if err != nil {
			c.log.Error("list failed", "resource", s.resource.Resource, "err", err)
			c.metrics.Inc("llm_operator_watch_restarts_total", metrics.Labels{"resource": s.resource.Resource, "reason": "list_error"})
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		for _, o := range items {
			c.enqueue(s.keys(o))
		}
		if first {
			c.synced.Add(1)
			first = false
		}

		resync := time.Now().Add(c.opt.Resync)
		for ctx.Err() == nil && time.Now().Before(resync) {
			events := make(chan kube.Event, 64)
			done := make(chan error, 1)
			wctx, cancel := context.WithDeadline(ctx, resync)
			go func() { done <- c.client.Watch(wctx, s.resource, s.namespace, s.selector, rv, events) }()
			err = c.drain(events, done, s, &rv)
			cancel()
			if kube.IsGone(err) {
				c.metrics.Inc("llm_operator_watch_restarts_total", metrics.Labels{"resource": s.resource.Resource, "reason": "expired"})
				break // list again
			}
			if err != nil && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				c.log.Warn("watch failed", "resource", s.resource.Resource, "err", err)
				c.metrics.Inc("llm_operator_watch_restarts_total", metrics.Labels{"resource": s.resource.Resource, "reason": "error"})
				if !sleep(ctx, time.Second) {
					return
				}
			}
		}
	}
}

func (c *Controller) drain(events <-chan kube.Event, done <-chan error, s source, rv *string) error {
	for {
		select {
		case ev := <-events:
			if v := kube.ResourceVersion(ev.Object); v != "" {
				*rv = v
			}
			if ev.Type != "BOOKMARK" {
				c.enqueue(s.keys(ev.Object))
			}
		case err := <-done:
			for {
				select {
				case ev := <-events:
					if v := kube.ResourceVersion(ev.Object); v != "" {
						*rv = v
					}
					if ev.Type != "BOOKMARK" {
						c.enqueue(s.keys(ev.Object))
					}
				default:
					return err
				}
			}
		}
	}
}

func (c *Controller) enqueue(keys []string) {
	for _, k := range keys {
		c.queue.Add(k)
	}
	c.metrics.Set("llm_operator_queue_depth", nil, float64(c.queue.Len()))
}

func (c *Controller) processNext(ctx context.Context) bool {
	key, ok := c.queue.Get()
	if !ok {
		return false
	}
	defer c.queue.Done(key)
	start := time.Now()
	err := c.Reconcile(ctx, key)
	c.metrics.Observe("llm_operator_reconcile_duration_seconds", nil, time.Since(start).Seconds())
	c.metrics.Set("llm_operator_queue_depth", nil, float64(c.queue.Len()))
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		wait := c.queue.Retry(key)
		c.metrics.Inc("llm_operator_reconciles_total", metrics.Labels{"result": "error"})
		c.log.Error("reconcile failed", "key", printable(key), "err", err, "retry_in", wait.String())
		return true
	}
	c.queue.Forget(key)
	c.metrics.Inc("llm_operator_reconciles_total", metrics.Labels{"result": "ok"})
	return true
}

func printable(key string) string {
	if key == gatewayKey {
		return "<gateway config>"
	}
	return key
}

// Reconcile brings one key in line with its spec.
func (c *Controller) Reconcile(ctx context.Context, key string) error {
	if key == gatewayKey {
		return c.syncGateway(ctx)
	}
	ns, name, _ := strings.Cut(key, "/")
	raw, err := c.client.Get(ctx, kube.LLMDeployments, ns, name)
	if kube.IsNotFound(err) {
		// Owned objects go with it through the garbage collector; only the
		// shared gateway config needs rebuilding.
		c.queueGateway()
		return nil
	}
	if err != nil {
		return err
	}
	d, err := decode(raw)
	if err != nil {
		return err
	}
	if d.Metadata.DeletionTimestamp != "" {
		c.queueGateway()
		return nil
	}

	spec := d.Spec.Defaulted()
	if errs := spec.Validate(); len(errs) > 0 {
		st := d.Status
		st.ObservedGeneration = d.Metadata.Generation
		st.Conditions = c.setCondition(st.Conditions, d.Metadata.Generation, api.CondReady, false, "InvalidSpec", strings.Join(errs, "; "))
		return c.patchStatus(ctx, d, st)
	}

	caps, err := c.capabilities(ctx)
	if err != nil {
		return err
	}
	var applyErr error
	var deployment kube.Object
	for _, obj := range render.All(d, spec, caps, c.opt.Render) {
		res, ok := kube.ByKind(obj["apiVersion"].(string), obj["kind"].(string))
		if !ok {
			return fmt.Errorf("render produced an unknown kind %v", obj["kind"])
		}
		applied, err := c.client.Apply(ctx, res, obj, FieldManager)
		if err != nil {
			applyErr = errors.Join(applyErr, fmt.Errorf("%s: %w", res.Kind, err))
			continue
		}
		if res == kube.Deployments {
			deployment = applied
		}
	}

	st := c.status(ctx, d, spec, caps, deployment, applyErr)
	if err := c.patchStatus(ctx, d, st); err != nil {
		return errors.Join(applyErr, err)
	}
	c.queueGateway()
	return applyErr
}

func (c *Controller) queueGateway() {
	if c.opt.Gateway.Base.set() && c.opt.Gateway.Output.set() {
		c.queue.Add(gatewayKey)
	}
}

func decode(raw kube.Object) (*api.LLMDeployment, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return api.Decode(b)
}

// capabilities checks which optional APIs the cluster serves, at most once
// per CapsTTL, so installing KEDA later is picked up without a restart.
func (c *Controller) capabilities(ctx context.Context) (render.Capabilities, error) {
	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	if !c.capsTime.IsZero() && c.now().Sub(c.capsTime) < c.opt.CapsTTL {
		return c.caps, nil
	}
	keda, err := c.client.Served(ctx, kube.ScaledObjects)
	if err != nil {
		return render.Capabilities{}, fmt.Errorf("discover KEDA: %w", err)
	}
	mon, err := c.client.Served(ctx, kube.PrometheusRules)
	if err != nil {
		return render.Capabilities{}, fmt.Errorf("discover Prometheus Operator: %w", err)
	}
	c.caps, c.capsTime = render.Capabilities{KEDA: keda, Monitoring: mon}, c.now()
	return c.caps, nil
}

func (c *Controller) status(ctx context.Context, d *api.LLMDeployment, spec api.Spec, caps render.Capabilities, dep kube.Object, applyErr error) api.Status {
	gen := d.Metadata.Generation
	st := d.Status
	st.ObservedGeneration = gen
	st.Endpoint = render.Endpoint(d)
	st.Replicas = kube.Int(dep, "status", "replicas")
	st.ReadyReplicas = kube.Int(dep, "status", "readyReplicas")
	conds := st.Conditions

	if applyErr != nil {
		conds = c.setCondition(conds, gen, api.CondReady, false, "ApplyFailed", applyErr.Error())
	} else {
		conds = c.setCondition(conds, gen, api.CondReady, true, "Applied", "all objects are applied")
	}

	switch {
	case st.ReadyReplicas > 0:
		conds = c.setCondition(conds, gen, api.CondServing, true, "Serving",
			fmt.Sprintf("%d of %d replicas ready", st.ReadyReplicas, st.Replicas))
	case st.Replicas == 0 && caps.KEDA && *spec.Scaling.MinReplicas == 0:
		conds = c.setCondition(conds, gen, api.CondServing, false, "ScaledToZero",
			"no demand; the gateway falls back until the pool wakes")
	default:
		conds = c.setCondition(conds, gen, api.CondServing, false, "Starting",
			fmt.Sprintf("0 of %d replicas ready", st.Replicas))
	}

	if caps.KEDA {
		conds = c.setCondition(conds, gen, api.CondAutoscaling, true, "KEDA",
			fmt.Sprintf("%d to %d replicas on queue depth", *spec.Scaling.MinReplicas, spec.Scaling.MaxReplicas))
	} else {
		conds = c.setCondition(conds, gen, api.CondAutoscaling, false, "KEDANotInstalled",
			fmt.Sprintf("running a fixed %d replicas", max(*spec.Scaling.MinReplicas, 1)))
	}
	if caps.Monitoring {
		conds = c.setCondition(conds, gen, api.CondMonitoring, true, "PrometheusOperator", "ServiceMonitor and PrometheusRule applied")
	} else {
		conds = c.setCondition(conds, gen, api.CondMonitoring, false, "PrometheusOperatorNotInstalled", "no metrics scraping or alerts")
	}

	st.GatewayProvider = ""
	switch {
	case spec.Gateway == nil:
		conds = removeCondition(conds, api.CondGateway)
	case !c.opt.Gateway.Base.set():
		conds = c.setCondition(conds, gen, api.CondGateway, false, "GatewaySyncDisabled",
			"the operator was started without --gateway-base-config")
	default:
		res, err := c.mergeGateway(ctx)
		o, ok := res.Outcomes[d.Key()]
		switch {
		case err != nil:
			conds = c.setCondition(conds, gen, api.CondGateway, false, "BaseConfigError", err.Error())
		case !ok:
			conds = c.setCondition(conds, gen, api.CondGateway, false, "Pending", "not in the gateway config yet")
		case o.Applied:
			st.GatewayProvider = render.Provider(d)
			conds = c.setCondition(conds, gen, api.CondGateway, true, o.Reason, o.Message)
		default:
			conds = c.setCondition(conds, gen, api.CondGateway, false, o.Reason, o.Message)
		}
	}
	st.Conditions = conds
	return st
}

// setCondition updates or adds a condition, keeping its transition time
// unless its status actually changed.
func (c *Controller) setCondition(conds []api.Condition, gen int64, typ string, ok bool, reason, msg string) []api.Condition {
	status := "False"
	if ok {
		status = "True"
	}
	out := append([]api.Condition(nil), conds...)
	for i := range out {
		if out[i].Type == typ {
			if out[i].Status != status {
				out[i].LastTransitionTime = c.now().UTC().Format(time.RFC3339)
			}
			out[i].Status, out[i].Reason, out[i].Message, out[i].ObservedGeneration = status, reason, msg, gen
			return out
		}
	}
	return append(out, api.Condition{Type: typ, Status: status, Reason: reason, Message: msg,
		ObservedGeneration: gen, LastTransitionTime: c.now().UTC().Format(time.RFC3339)})
}

func removeCondition(conds []api.Condition, typ string) []api.Condition {
	var out []api.Condition
	for _, c := range conds {
		if c.Type != typ {
			out = append(out, c)
		}
	}
	return out
}

// patchStatus writes the status only when it changed. Writing an unchanged
// status would trigger a watch event, another reconcile, and so on forever.
func (c *Controller) patchStatus(ctx context.Context, d *api.LLMDeployment, st api.Status) error {
	if reflect.DeepEqual(normalise(d.Status), normalise(st)) {
		return nil
	}
	// conditions is a whole-list replace under merge patch, which is what we
	// want: the list sent is the complete, current set.
	return c.client.PatchStatus(ctx, kube.LLMDeployments, d.Metadata.Namespace, d.Metadata.Name, st)
}

func normalise(s api.Status) api.Status {
	if len(s.Conditions) == 0 {
		s.Conditions = nil
	}
	return s
}

// routes lists the LLMDeployments that ask for a gateway route.
func (c *Controller) routes(ctx context.Context) ([]gateway.Route, []string, error) {
	items, _, err := c.client.List(ctx, kube.LLMDeployments, "", "")
	if err != nil {
		return nil, nil, err
	}
	var routes []gateway.Route
	var keys []string
	for _, raw := range items {
		d, err := decode(raw)
		if err != nil || d.Metadata.DeletionTimestamp != "" {
			continue
		}
		s := d.Spec.Defaulted()
		if s.Gateway == nil || len(s.Validate()) > 0 {
			continue
		}
		keys = append(keys, d.Key())
		routes = append(routes, gateway.Route{
			Key: d.Key(), Created: d.Metadata.CreationTimestamp,
			Provider: render.Provider(d), BaseURL: render.Endpoint(d), Model: s.ServedName,
			Aliases: s.Gateway.Aliases, Fallback: s.Gateway.Fallback, TimeoutSeconds: s.Gateway.TimeoutSeconds,
		})
	}
	return routes, keys, nil
}

func (c *Controller) mergeGateway(ctx context.Context) (gateway.Result, error) {
	g := c.opt.Gateway
	cm, err := c.client.Get(ctx, kube.ConfigMaps, g.Base.Namespace, g.Base.Name)
	if err != nil {
		return gateway.Result{}, fmt.Errorf("read base config %s/%s: %w", g.Base.Namespace, g.Base.Name, err)
	}
	data, _ := cm["data"].(kube.Object)
	base, _ := data[g.Key].(string)
	if base == "" {
		return gateway.Result{}, fmt.Errorf("base config %s/%s has no %q key", g.Base.Namespace, g.Base.Name, g.Key)
	}
	routes, _, err := c.routes(ctx)
	if err != nil {
		return gateway.Result{}, err
	}
	return gateway.Merge([]byte(base), routes)
}

// syncGateway writes the merged gateway config and rolls the gateway when
// it changed. When the result differs from last time, every routed
// LLMDeployment is queued so its GatewayRoute condition catches up.
func (c *Controller) syncGateway(ctx context.Context) error {
	g := c.opt.Gateway
	res, err := c.mergeGateway(ctx)
	if err != nil {
		c.metrics.Inc("llm_operator_gateway_syncs_total", metrics.Labels{"result": "error"})
		return err
	}
	out := kube.Object{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": kube.Object{
			"name": g.Output.Name, "namespace": g.Output.Namespace,
			"labels":      kube.Object{render.LabelManagedBy: render.ManagerName},
			"annotations": kube.Object{HashAnnotation: res.Hash},
		},
		"data": kube.Object{g.Key: string(res.Config)},
	}
	if _, err := c.client.Apply(ctx, kube.ConfigMaps, out, FieldManager); err != nil {
		c.metrics.Inc("llm_operator_gateway_syncs_total", metrics.Labels{"result": "error"})
		return err
	}
	if g.Deployment.set() {
		// A partial apply under its own field manager: the operator owns
		// this one annotation on the gateway, nothing else.
		roll := kube.Object{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": kube.Object{"name": g.Deployment.Name, "namespace": g.Deployment.Namespace},
			"spec": kube.Object{"template": kube.Object{"metadata": kube.Object{
				"annotations": kube.Object{HashAnnotation: res.Hash}}}},
		}
		if _, err := c.client.Apply(ctx, kube.Deployments, roll, FieldManager+"-gateway"); err != nil {
			c.metrics.Inc("llm_operator_gateway_syncs_total", metrics.Labels{"result": "error"})
			return fmt.Errorf("roll gateway: %w", err)
		}
	}
	c.metrics.Inc("llm_operator_gateway_syncs_total", metrics.Labels{"result": "ok"})

	c.gatewayMu.Lock()
	changed := res.Hash != c.gatewayHash
	c.gatewayHash = res.Hash
	c.gatewayMu.Unlock()
	if changed {
		c.log.Info("gateway config updated", "hash", res.Hash)
		_, keys, err := c.routes(ctx)
		if err != nil {
			return err
		}
		c.enqueue(keys)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
