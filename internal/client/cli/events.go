package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

type serverEvent struct {
	Server string `json:"server"`
	proto.Event
}

type stream struct {
	remote
	sub   state.Subscription
	after int64
}

type eventBatch struct {
	limit int64
	items []serverEvent
	gaps  []object
}

type reply struct {
	s         *stream
	page      proto.EventsResponse
	err       error
	delivered int
}

// Merge heads so even a clock adjustment cannot reorder one server's sequence.
func (b *eventBatch) merge(pages []reply) {
	for b.limit == 0 || int64(len(b.items)) < b.limit {
		var chosen *reply
		var next proto.Event
		for i := range pages {
			p := &pages[i]
			if p.delivered == len(p.page.Items) {
				continue
			}
			ev := p.page.Items[p.delivered]
			if chosen == nil || ev.Time.Before(next.Time) || ev.Time.Equal(next.Time) && p.s.name < chosen.s.name {
				chosen, next = p, ev
			}
		}
		if chosen == nil {
			return
		}
		b.items = append(b.items, serverEvent{chosen.s.name, next})
		chosen.delivered++
	}
}

func (c *command) eventCursor(ctx context.Context, s *stream, filtered bool) (int64, error) {
	after, err := c.State.Cursor(ctx, s.sub)
	if !errors.Is(err, sql.ErrNoRows) {
		return after, err
	}
	if filtered {
		relays, e := c.Relays(ctx, c.Config.Servers)
		if e != nil {
			return 0, e
		}
		for _, other := range append(slices.Clone(c.Config.Servers), relays...) {
			if other.Disabled || other.Name == s.name {
				continue
			}
			if err := c.State.CheckTaskSubscription(ctx, s.sub.Name, other.Name); err != nil {
				return 0, err
			}
		}
	}
	head, err := s.GetEvents(ctx, proto.EventsRequest{})
	if err != nil {
		return 0, err
	}
	return c.State.InitCursor(ctx, s.sub, head.LastSeq)
}

func (c *command) readEvents(ctx context.Context, batch *eventBatch) error {
	if len(c.args) != 0 {
		return invalid("unexpected events argument")
	}
	follow := c.has("follow")
	if follow && c.has("wait") {
		return invalid("--follow and --wait are mutually exclusive")
	}
	var task string
	if h := c.get("task"); h != "" {
		name, id, err := pack.Handle(h)
		if err != nil || h != name+"/"+id || c.has("server") && name != c.get("server") {
			return invalid("invalid task filter")
		}
		c.flags["server"] = []string{name}
		task = id
	}
	wait := c.get("wait")
	if _, err := strconv.ParseUint(wait, 10, 64); err == nil {
		wait += "s"
	}
	d, err := duration(wait, 0)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(d)
	if batch != nil {
		// A zero wait skips long polling but still bounds the initial HTTP exchanges.
		end := deadline
		if d == 0 {
			end = time.Now().Add(time.Duration(c.Config.MCP.MaxWait))
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end)
		defer cancel()
	}
	names, err := c.names(ctx)
	if err != nil {
		return err
	}
	filter, _ := json.Marshal(object{"task": task})
	var streams []*stream
	for _, name := range names {
		r, e := c.connect(ctx, name)
		if e != nil {
			return e
		}
		s := &stream{remote: r, sub: state.Subscription{InstanceID: r.info.InstanceID, UserName: r.info.User, Name: c.get("sub"), FilterJSON: filter}}
		if c.has("sub") {
			s.after, e = c.eventCursor(ctx, s, task != "")
			if e != nil {
				return e
			}
		}
		streams = append(streams, s)
	}
	enc := json.NewEncoder(c.out)
	pending := map[*stream]reply{}
	poll := false
	for {
		var pages []reply
		ch := make(chan reply, len(streams))
		round, cancel := context.WithCancel(ctx)
		for _, s := range streams {
			go func() {
				q := proto.EventsRequest{Task: task, After: &s.after}
				if poll {
					q.WaitS = max(0, int64(time.Until(deadline)/time.Second))
					if follow {
						q.WaitS = 15
					}
					if maxWait := s.info.Limits.MaxWaitS; maxWait > 0 {
						q.WaitS = min(q.WaitS, maxWait)
					}
				}
				page, e := s.GetEvents(round, q)
				ch <- reply{s: s, page: page, err: e}
			}()
		}
		found := false
		for range streams {
			a := <-ch
			if a.err != nil {
				if poll && errors.Is(a.err, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded {
					continue
				}
				if found && errors.Is(a.err, context.Canceled) {
					continue
				}
				cancel()
				return a.err
			}
			p := a.page
			if p.Gap || len(p.Items) > 0 {
				found = true
				if poll {
					cancel()
				}
			}
			pages = append(pages, a)
		}
		cancel()
		// A long poll is a wake-up signal. Include peers canceled in the
		// same round before applying the shared MCP delivery limit.
		if batch != nil && found && len(pages) < len(streams) {
			poll = false
			continue
		}
		for i := range pages {
			a := &pages[i]
			s, p := a.s, a.page
			if p.Gap {
				gap := object{"server": s.name, "gap": true, "message": "Events were removed after the cursor. The exact interval is unknown and x.* events cannot be recovered from task status."}
				if batch != nil {
					batch.gaps = append(batch.gaps, gap)
				} else if err = enc.Encode(gap); err != nil {
					return err
				}
			}
			for j := range p.Items {
				ev := &p.Items[j]
				if ev.Task != "" {
					ev.Task = s.name + "/" + ev.Task
				}
				if batch == nil {
					if err = enc.Encode(serverEvent{s.name, *ev}); err != nil {
						return err
					}
					a.delivered++
				}
			}
		}
		for _, a := range pages {
			a.s.after = a.page.LastSeq
		}
		if batch != nil {
			batch.merge(pages)
		}
		if c.has("sub") {
			// A timed-out poll must not discard an earlier filtered page.
			for _, a := range pages {
				pending[a.s] = a
			}
			advance := func() error {
				for _, a := range pending {
					n, e := c.State.AdvanceCursor(context.WithoutCancel(ctx), a.s.sub, a.page, a.delivered)
					if e != nil {
						return e
					}
					a.s.after = n
				}
				clear(pending)
				return nil
			}
			if batch != nil {
				// Only commit the page represented by the successfully written frame.
				c.afterWrite = advance
			} else if err := advance(); err != nil {
				return err
			}
		}
		// After a long poll cancels slower peers, drain all servers before waiting again.
		poll = !found
		if follow {
			if !found {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(100 * time.Millisecond):
				}
			}
			continue
		}
		if found || time.Until(deadline) <= 0 {
			return nil
		}
		if time.Until(deadline) < time.Second {
			time.Sleep(min(50*time.Millisecond, time.Until(deadline)))
		}
	}
}

func (c *command) emit(ctx context.Context) (object, error) {
	if len(c.args) != 2 || !strings.HasPrefix(c.args[1], "x.") || len(c.args[1]) == 2 {
		return nil, invalid("expected emit <server> x.<type>")
	}
	name := c.args[0]
	q := proto.PublishEventRequest{Type: c.args[1]}
	if h := c.get("task"); h != "" {
		s, id, err := pack.Handle(h)
		if err != nil || s != name || h != s+"/"+id {
			return nil, invalid("expected task handle on " + name)
		}
		q.Task = id
	}
	if c.has("data") {
		q.Data = json.RawMessage(c.get("data"))
		if len(q.Data) > proto.MaxEventDataBytes {
			return nil, invalid("--data exceeds 64 KiB")
		}
		if _, err := proto.Canonicalize(q.Data); err != nil {
			return nil, invalid("invalid JSON for --data")
		}
	}
	r, err := c.connect(ctx, name)
	if err != nil {
		return nil, err
	}
	event, err := r.PostEvent(ctx, q)
	if err != nil {
		return nil, err
	}
	return object{"server": name, "event": event}, nil
}
