package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/idgen"
)

type claim struct {
	*Router
	id       string
	lease    state.Lease
	run      state.Run
	retry    *state.Retry
	deadline time.Time
}

// Fence at the transport boundary, including probe, upload and cancel
// requests that can occur long after the initial lease acquisition.
type guarded struct {
	base  http.RoundTripper
	check func(context.Context) error
}

func (g guarded) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.check(req.Context()); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return g.base.RoundTrip(req)
}

func (a *claim) check(ctx context.Context) error {
	return a.State.CheckLease(ctx, a.id, a.lease, a.retry != nil)
}

func (a *claim) release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.State.Release(ctx, a.id, a.lease, a.retry != nil)
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// A completed row can be observed without owning it. Never wait beyond
// this caller's deadline, even when the other owner keeps renewing.
func (r Router) acquire(ctx context.Context, id string, retry bool, deadline time.Time) (*claim, error) {
	owner, err := idgen.Operation()
	if err != nil {
		return nil, err
	}
	ttl := r.LeaseTTL
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	a := &claim{Router: &r, id: id, deadline: deadline}
	for {
		if retry {
			var v state.Retry
			v, err = r.State.AcquireRetry(ctx, state.Retry{RootHandle: id}, owner, ttl)
			if errors.Is(err, state.ErrLeaseHeld) {
				old, e := r.State.GetRetry(ctx, id)
				if e != nil {
					return nil, e
				}
				if old.NewHandle != "" {
					v, err = old, nil
				}
			}
			a.retry = &v
			a.lease = v.Lease
		} else {
			a.run, err = r.State.AcquireRun(ctx, state.Run{RunID: id}, owner, ttl)
			if errors.Is(err, state.ErrLeaseHeld) {
				old, e := r.State.GetRun(ctx, id)
				if e != nil {
					return nil, e
				}
				if len(old.HandleJSON) > 0 {
					a.run, err = old, nil
				}
			}
			a.lease = a.run.Lease
		}
		if !errors.Is(err, state.ErrLeaseHeld) {
			break
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fail(4, "submitting", "another process is submitting "+id)
		}
		if err = pause(ctx, min(left, 25*time.Millisecond)); err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	if a.lease.Owner != owner {
		a.lease = state.Lease{}
	}
	base := r.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	r.Transport = guarded{base, a.check}
	return a, nil
}

func (a *claim) submission() state.Submission {
	if a.retry != nil {
		return a.retry.Submission
	}
	return a.run.Submission
}

func (a *claim) save(ctx context.Context, s state.Submission, m metadata) error {
	if err := a.check(ctx); err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if a.retry != nil {
		a.retry.Submission = s
		a.retry.Attempt = m.Records[m.Root].Attempt
		if err = a.State.PrepareRetry(ctx, *a.retry, raw); err != nil {
			return err
		}
		v, e := a.State.GetRetry(ctx, a.id)
		if e != nil {
			return e
		}
		a.retry = &v
	} else {
		a.run.Submission = s
		a.run.SpecJSON = raw
		if err = a.State.SaveRun(ctx, a.run); err != nil {
			return err
		}
		a.run, err = a.State.GetRun(ctx, a.id)
		if err != nil {
			return err
		}
	}
	return a.check(ctx)
}

func (a *claim) load(ctx context.Context) (metadata, error) {
	raw := a.run.SpecJSON
	if a.retry != nil {
		var err error
		raw, err = a.State.RetrySpec(ctx, a.id)
		if err != nil {
			return metadata{}, err
		}
	}
	var m metadata
	err := json.Unmarshal(raw, &m)
	return m, err
}
