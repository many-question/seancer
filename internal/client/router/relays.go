package router

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func (r *Router) Bind(ctx context.Context, s config.Server, i proto.Info, accept bool) error {
	if i.InstanceID == "" || i.User == "" {
		return errors.New("missing server identity")
	}
	bind := r.State.BindServer
	if accept {
		bind = r.State.AcceptServer
	}
	if err := bind(ctx, s.Name, s.URL, i.InstanceID, i.User); err != nil {
		if errors.Is(err, state.ErrInstanceChanged) && s.RelayVia == "" {
			_ = r.State.ClearRelays(ctx, s.Name)
		}
		return err
	}
	if s.RelayVia != "" {
		return nil
	}
	var items []state.Relay
	if s.Discover() && slices.Contains(i.Features, "relays") {
		seen := map[string]bool{}
		for _, v := range i.Relays {
			if !proto.ValidRelayName(v.Name) || seen[v.Name] {
				continue
			}
			seen[v.Name] = true
			items = append(items, state.Relay{Gateway: s.Name, Instance: i.InstanceID, Name: v.Name, Alias: v.Name, URL: strings.TrimRight(s.URL, "/") + "/v1/relays/" + v.Name})
		}
	}
	return r.State.SyncRelays(ctx, s.Name, items)
}

// Resolve aliases in configuration order, independent of probe completion order.
func (r *Router) Relays(ctx context.Context, configured []config.Server) ([]config.Server, error) {
	rows, err := r.State.Relays(ctx)
	if err != nil {
		return nil, err
	}
	explicit, used := map[string]bool{}, map[string]bool{}
	for _, s := range configured {
		explicit[s.Name] = true
	}
	var out []config.Server
	for _, gw := range configured {
		if gw.Disabled || !gw.Discover() {
			continue
		}
		for _, v := range rows {
			if v.Gateway != gw.Name || explicit[v.Name] || v.URL != strings.TrimRight(gw.URL, "/")+"/v1/relays/"+v.Name {
				continue
			}
			alias := v.Name
			if used[alias] {
				alias = gw.Name + "." + alias
			}
			if explicit[alias] || used[alias] {
				continue
			}
			if alias != v.Alias {
				v.Alias = alias
				if err := r.State.SetRelayAlias(ctx, v); err != nil {
					return nil, err
				}
			}
			used[alias] = true
			virtual := gw
			virtual.Name, virtual.URL, virtual.RelayVia = alias, v.URL, gw.Name
			out = append(out, virtual)
		}
	}
	return out, nil
}

func (r *Router) refresh(ctx context.Context, configured []config.Server) {
	var wg sync.WaitGroup
	for _, s := range configured {
		if s.Disabled || !s.Discover() {
			continue
		}
		wg.Go(func() {
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			c, err := r.ClientFor(probe, s)
			if err != nil {
				return
			}
			if i, e := c.Info(probe); e == nil {
				_ = r.Bind(probe, s, i, false)
			}
		})
	}
	wg.Wait()
}

func (r *Router) Lookup(ctx context.Context, configured []config.Server, name string) (config.Server, bool) {
	for _, s := range configured {
		if s.Name == name {
			return s, !s.Disabled
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if attempt == 1 {
			r.refresh(ctx, configured)
		}
		relays, err := r.Relays(ctx, configured)
		if err != nil {
			break
		}
		for _, s := range relays {
			if s.Name == name {
				return s, true
			}
		}
	}
	return config.Server{}, false
}
