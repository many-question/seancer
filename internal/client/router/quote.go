package router

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/proto"
)

type spec struct {
	kind, version string
	mode          proto.Mode
	resources     proto.Resources
}

func scope(t proto.TaskRequest) spec { return spec{t.Kind, value(t.KindVersion), t.Mode, t.Resources} }

func draining(err error) (string, bool) {
	var ae *api.APIError
	if !errors.As(err, &ae) || ae.StatusCode != 503 || ae.ErrorResponse.Error.Code != proto.Busy {
		return "", false
	}
	message := ae.ErrorResponse.Error.Message
	const prefix = "server is draining"
	if message == prefix {
		return "", true
	}
	return strings.CutPrefix(message, prefix+": ")
}

func (r *Router) quote(ctx context.Context, j *job, c *Candidate) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.route.QuoteTimeout))
	defer cancel()
	c.ComputePerMin, c.PriceUnit, c.StartNow = 0, "", true
	c.expires = time.Time{}
	c.PriceMultiplier = 0
	defer func() {
		if c.PriceMultiplier == 0 && c.info.Price.Multiplier > 0 {
			c.PriceMultiplier = c.info.Price.Multiplier
		}
	}()
	if t := c.Tasks[""]; t.Mode == proto.Call {
		cached, err := r.State.Quotes(ctx, c.info.InstanceID, c.info.User)
		if err != nil {
			c.exclude("no_quote", err)
			return
		}
		for _, q := range cached {
			if scope(t) == (spec{q.Kind, value(q.KindVersion), q.Mode, q.Resources}) {
				t.Quote = q.ID
				c.Tasks[""] = t
				c.ComputePerMin, c.PriceUnit = q.Price.ComputePerMin, q.Price.Unit
				break
			}
		}
		return
	}
	groups := map[spec][]string{}
	for _, n := range j.names {
		key := scope(c.Tasks[n])
		groups[key] = append(groups[key], n)
	}
	for _, n := range j.names {
		key := scope(c.Tasks[n])
		names := groups[key]
		delete(groups, key)
		for len(names) > 0 {
			t := c.Tasks[names[0]]
			t.Quote = ""
			t.After = slices.DeleteFunc(slices.Clone(t.After), func(h string) bool { return strings.HasPrefix(h, "@") })
			t.Inputs = maps.Clone(t.Inputs)
			maps.DeleteFunc(t.Inputs, func(_ string, v proto.InputRef) bool { return strings.HasPrefix(v.File, "@") })
			count := int64(len(names))
			q, err := c.client.Quote(ctx, proto.QuoteRequest{TaskRequest: t, Count: &count})
			if err != nil {
				var a *api.APIError
				if reason, ok := draining(err); ok {
					c.exclude("draining", reason)
					return
				}
				c.badRequest = errors.As(err, &a) && a.StatusCode == 400
				c.exclude("no_quote", err)
				return
			}
			if q.MaxTasks < 1 || q.ID == "" || q.Price.Unit == "" || !q.ExpiresAt.IsZero() && !q.ExpiresAt.After(time.Now()) {
				c.exclude("no_quote", "invalid quote")
				return
			}
			if c.PriceUnit != "" && c.PriceUnit != q.Price.Unit && j.route.Strategy != "priority" {
				c.mixedUnits = true
				return
			}
			if !q.ExpiresAt.IsZero() && (c.expires.IsZero() || q.ExpiresAt.Before(c.expires)) {
				c.expires = q.ExpiresAt
			}
			c.PriceMultiplier = max(c.PriceMultiplier, q.PriceMultiplier)
			c.PriceUnit = q.Price.Unit
			used := min(count, q.MaxTasks)
			for _, name := range names[:used] {
				task := c.Tasks[name]
				task.Quote = q.ID
				c.Tasks[name] = task
				if !slices.ContainsFunc(task.After, func(s string) bool { return strings.HasPrefix(s, "@") }) {
					c.StartNow = c.StartNow && q.StartNow
				}
				c.ComputePerMin += q.Price.ComputePerMin
			}
			names = names[used:]
		}
	}
}

// Compare only metrics present on both nodes. Missing telemetry cannot
// make an older server look idle.
func pressure(a, b proto.Info) float64 {
	var score float64
	if x, y := a.HostLoad, b.HostLoad; x != nil && y != nil && x.CPUCount > 0 && y.CPUCount > 0 {
		score = x.Load1 / float64(x.CPUCount)
	}
	if x, y := effectiveCapacity(a), effectiveCapacity(b); x != nil && y != nil {
		if x.TotalCPU > 0 && y.TotalCPU > 0 {
			score = max(score, 1-float64(x.FreeCPU)/float64(x.TotalCPU))
		}
		if x.TotalMemoryMB > 0 && y.TotalMemoryMB > 0 {
			score = max(score, 1-float64(x.FreeMemoryMB)/float64(x.TotalMemoryMB))
		}
	}
	return score
}

func rank(p *Placement, route config.Routing) ([]*Candidate, error) {
	var ready []*Candidate
	var details []string
	var bad, unit string
	priority := route.Strategy == "priority"
	for _, c := range p.Candidates {
		if c.mixedUnits {
			return nil, fail(2, "price_unit", "different price.unit values: use priority or restrict servers")
		}
		if c.Excluded != "" {
			details = append(details, c.Server+": "+c.Excluded+" "+c.Detail)
			if c.badRequest {
				bad = c.Detail
			}
			continue
		}
		if !priority && c.PriceUnit != "" {
			if unit != "" && unit != c.PriceUnit {
				return nil, fail(2, "price_unit", "different price.unit values: use priority or restrict servers")
			}
			unit = c.PriceUnit
		}
		ready = append(ready, c)
	}
	if len(ready) == 0 {
		if len(p.Candidates) == 1 && strings.HasPrefix(p.Candidates[0].Excluded, "tls_") {
			return nil, fail(3, p.Candidates[0].Excluded, p.Candidates[0].Detail)
		}
		if bad != "" {
			return nil, fail(2, "bad_request", bad)
		}
		return nil, fail(3, "no_server", strings.Join(details, "; "))
	}
	index := func(s string) int {
		i := slices.Index(route.Order, s)
		if i < 0 {
			return len(route.Order)
		}
		return i
	}
	slices.SortStableFunc(ready, func(a, b *Candidate) int {
		if priority {
			return index(a.Server) - index(b.Server)
		}
		if (a.PriceUnit == "") != (b.PriceUnit == "") {
			if a.PriceUnit == "" {
				return 1
			}
			return -1
		}
		if a.ComputePerMin < b.ComputePerMin {
			return -1
		}
		if a.ComputePerMin > b.ComputePerMin {
			return 1
		}
		return 0
	})
	// Pairwise telemetry availability isn't a total order. Break ties
	// only within one price and start class, preserving the queued fallback.
	if !priority {
		for i, c := range ready {
			if c.PriceUnit == "" {
				continue
			}
			pos := i
			for j := i - 1; j >= 0 && ready[j].ComputePerMin == c.ComputePerMin; j-- {
				prev := ready[j]
				if prev.StartNow != c.StartNow {
					continue
				}
				if pressure(c.info, prev.info) < pressure(prev.info, c.info) {
					ready[pos], ready[j] = prev, c
					pos = j
				} else {
					break
				}
			}
		}
	}
	p.Order = nil
	if !priority {
		for _, c := range ready {
			if c.StartNow && c.Tried == "" {
				p.Order = append(p.Order, c.Server)
			}
		}
	}
	for _, c := range ready {
		if !slices.Contains(p.Order, c.Server) {
			p.Order = append(p.Order, c.Server)
		}
	}
	for _, c := range ready {
		if c.Server == p.Order[0] {
			p.selectServer(c)
			break
		}
	}
	return ready, nil
}
