// Package leader elects one operator replica with a coordination.k8s.io
// Lease, the same protocol client-go uses: the holder renews the lease
// every RetryPeriod, others take over only after it has gone unrenewed for
// LeaseDuration, and every write uses the resourceVersion it read, so two
// candidates can never both win.
package leader

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sillykea/llm-operator/internal/kube"
)

const microTime = "2006-01-02T15:04:05.000000Z07:00"

// Elector runs one candidate.
type Elector struct {
	Client        *kube.Client
	Namespace     string
	Name          string
	Identity      string
	LeaseDuration time.Duration // others wait this long after the last renewal
	RenewDeadline time.Duration // the leader gives up if it cannot renew for this long
	RetryPeriod   time.Duration
	Log           *slog.Logger
	Now           func() time.Time
	OnChange      func(leading bool)
}

// ErrLostLease is returned when the leader could not renew in time. The
// process should exit: another replica may already be acting as leader.
var ErrLostLease = errors.New("lost the leader lease")

// Run blocks until ctx is cancelled or leadership is lost. While leading,
// lead runs with a context cancelled the moment leadership ends.
func (e *Elector) Run(ctx context.Context, lead func(context.Context)) error {
	e.defaults()
	for {
		ok, err := e.tryAcquireOrRenew(ctx)
		if err != nil && ctx.Err() == nil {
			e.Log.Warn("leader election", "err", err)
		}
		if ok {
			break
		}
		if !wait(ctx, e.RetryPeriod) {
			return ctx.Err()
		}
	}
	e.Log.Info("became leader", "lease", e.Namespace+"/"+e.Name, "identity", e.Identity)
	e.notify(true)
	defer e.notify(false)

	leadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		lead(leadCtx)
	}()

	lastRenew := e.Now()
	for {
		if !wait(ctx, e.RetryPeriod) {
			cancel()
			<-done
			e.release()
			return ctx.Err()
		}
		ok, err := e.tryAcquireOrRenew(ctx)
		if ok {
			lastRenew = e.Now()
			continue
		}
		if err != nil {
			e.Log.Warn("renewing leader lease", "err", err)
		}
		if e.Now().Sub(lastRenew) > e.RenewDeadline || (err == nil && !ok) {
			// Either renewals kept failing, or someone else holds the lease.
			cancel()
			<-done
			return ErrLostLease
		}
	}
}

func (e *Elector) defaults() {
	if e.LeaseDuration == 0 {
		e.LeaseDuration = 15 * time.Second
	}
	if e.RenewDeadline == 0 {
		e.RenewDeadline = 10 * time.Second
	}
	if e.RetryPeriod == 0 {
		e.RetryPeriod = 2 * time.Second
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Log == nil {
		e.Log = slog.Default()
	}
}

func (e *Elector) notify(leading bool) {
	if e.OnChange != nil {
		e.OnChange(leading)
	}
}

// tryAcquireOrRenew returns true if this candidate holds the lease
// afterwards. A false with no error means someone else holds it.
func (e *Elector) tryAcquireOrRenew(ctx context.Context) (bool, error) {
	now := e.Now()
	lease, err := e.Client.Get(ctx, kube.Leases, e.Namespace, e.Name)
	if kube.IsNotFound(err) {
		_, err := e.Client.Create(ctx, kube.Leases, e.Namespace, kube.Object{
			"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
			"metadata": kube.Object{"name": e.Name, "namespace": e.Namespace},
			"spec":     e.spec(now, now, 0),
		})
		if kube.IsConflict(err) {
			return false, nil // another candidate created it first
		}
		return err == nil, err
	}
	if err != nil {
		return false, err
	}

	spec, _ := lease["spec"].(kube.Object)
	holder, _ := spec["holderIdentity"].(string)
	renewed, _ := time.Parse(microTime, str(spec["renewTime"]))
	duration := time.Duration(kube.Int(lease, "spec", "leaseDurationSeconds")) * time.Second
	transitions := kube.Int(lease, "spec", "leaseTransitions")
	acquired, _ := time.Parse(microTime, str(spec["acquireTime"]))

	if holder != e.Identity && holder != "" && now.Before(renewed.Add(duration)) {
		return false, nil // held, and renewed recently
	}
	if holder != e.Identity {
		acquired = now
		transitions++
	}
	lease["spec"] = e.spec(acquired, now, transitions)
	if _, err := e.Client.Update(ctx, kube.Leases, e.Namespace, e.Name, lease); err != nil {
		if kube.IsConflict(err) {
			return false, nil // someone wrote in between; read again next time
		}
		return false, err
	}
	return true, nil
}

func (e *Elector) spec(acquired, renewed time.Time, transitions int) kube.Object {
	return kube.Object{
		"holderIdentity":       e.Identity,
		"leaseDurationSeconds": int(e.LeaseDuration / time.Second),
		"acquireTime":          acquired.UTC().Format(microTime),
		"renewTime":            renewed.UTC().Format(microTime),
		"leaseTransitions":     transitions,
	}
}

// release gives the lease up on a clean shutdown, so the next replica does
// not have to wait for it to expire.
func (e *Elector) release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := e.Client.Get(ctx, kube.Leases, e.Namespace, e.Name)
	if err != nil {
		return
	}
	spec, _ := lease["spec"].(kube.Object)
	if str(spec["holderIdentity"]) != e.Identity {
		return
	}
	spec["holderIdentity"] = ""
	spec["leaseDurationSeconds"] = 1
	if _, err := e.Client.Update(ctx, kube.Leases, e.Namespace, e.Name, lease); err != nil {
		e.Log.Warn("releasing leader lease", "err", err)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// String describes the elector for logs.
func (e *Elector) String() string {
	return fmt.Sprintf("lease %s/%s as %s", e.Namespace, e.Name, e.Identity)
}
