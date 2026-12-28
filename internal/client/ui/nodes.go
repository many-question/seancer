package ui

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/proto"
)

func (s *service) summary(ctx context.Context, v config.Server, detail bool) object {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	c, i, err := s.connect(ctx, v, "")
	row := object{"name": v.Name, "url": v.URL, "info": i, "status": "online", "running": 0, "queued": 0, "tasks": []object{}}
	if v.RelayVia != "" {
		row["relay_via"] = v.RelayVia
	}
	if err == nil {
		var tasks []proto.Task
		tasks, err = c.AllTasks(ctx, proto.ListTasksRequest{})
		rows := []object{}
		running, queued := 0, 0
		for _, t := range tasks {
			if t.State == proto.Running {
				running++
			}
			if t.State == proto.Queued {
				queued++
			}
			rows = append(rows, object{
				"handle": v.Name + "/" + t.ID, "kind": t.Kind, "state": t.State, "mode": t.Mode,
				"labels": t.Labels, "created_at": t.CreatedAt, "ended_at": t.EndedAt,
				"resources": t.Resources, "usage": t.Usage, "verdict": verdict(t),
			})
		}
		row["tasks"], row["running"], row["queued"] = rows, running, queued
	}
	if err != nil {
		row["status"], row["error_code"] = "offline", code(err)
		if code(err) == "instance_changed" {
			row["status"] = "instance_changed"
		}
		return row
	}
	if usage, e := c.Usage(ctx, proto.UsageRequest{}); e == nil {
		row["usage"] = usage
	}
	if detail {
		if kinds, e := c.Kinds(ctx); e == nil {
			row["kinds"] = kinds.Items
		}
	} else if page, e := recent(ctx, c); e == nil {
		row["events"] = messages(v.Name, page)
	}
	return row
}

func verdict(t proto.Task) proto.Verdict {
	if t.Result != nil {
		return t.Result.Verdict
	}
	return ""
}

func (s *service) overview(w http.ResponseWriter, r *http.Request) {
	s = s.view()
	var group sync.WaitGroup
	configured := s.snapshot()
	rows := []object{}
	collect := func(list []config.Server) {
		var enabled []config.Server
		for _, v := range list {
			if !v.Disabled {
				enabled = append(enabled, v)
			}
		}
		part := make([]object, len(enabled))
		for j, v := range enabled {
			group.Go(func() { part[j] = s.summary(r.Context(), v, false) })
		}
		group.Wait()
		rows = append(rows, part...)
	}
	collect(configured)
	relays, _ := s.Relays(r.Context(), configured)
	collect(relays)
	send(w, object{"servers": rows})
}

func (s *service) node(w http.ResponseWriter, r *http.Request) {
	s = s.view()
	v, ok := s.Lookup(r.Context(), s.snapshot(), r.PathValue("name"))
	if !ok {
		fail(w, 404, "unknown_server")
		return
	}
	if r.Method == "POST" {
		_, _, err := s.connect(r.Context(), v, "accept")
		if err != nil {
			fail(w, 502, code(err))
			return
		}
		send(w, object{"ok": true})
		return
	}
	send(w, s.summary(r.Context(), v, true))
}

// Start near the high-water mark, then follow each server's own cursor.
func recent(ctx context.Context, c *api.Client) (proto.EventsResponse, error) {
	head, err := c.GetEvents(ctx, proto.EventsRequest{})
	if err != nil {
		return head, err
	}
	after := max(0, head.LastSeq-50)
	return c.GetEvents(ctx, proto.EventsRequest{After: &after})
}

func messages(name string, p proto.EventsResponse) []object {
	out := []object{}
	if p.Gap {
		out = append(out, object{"server": name, "gap": true, "seq": p.LastSeq})
	}
	for _, e := range p.Items {
		if e.Type == "task.state" || strings.HasPrefix(e.Type, "x.") {
			out = append(out, object{"server": name, "seq": e.Seq, "time": e.Time, "type": e.Type, "task": e.Task, "data": e.Data})
		}
	}
	return out
}

func (s *service) events(w http.ResponseWriter, r *http.Request) {
	s = s.view()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	w.Header().Set("Content-Type", "application/x-ndjson")
	flush := http.NewResponseController(w).Flush
	if flush() != nil {
		return
	}
	ch := make(chan object)
	var group sync.WaitGroup
	configured := s.snapshot()
	var connected sync.WaitGroup
	follow := r.URL.Query().Get("follow") == "1"
	launch := func(list []config.Server) {
		for _, v := range list {
			if v.Disabled {
				continue
			}
			connected.Add(1)
			group.Go(func() {
				c, i, err := s.connect(ctx, v, "")
				connected.Done()
				if err != nil {
					return
				}
				p, err := recent(ctx, c)
				for err == nil {
					for _, msg := range messages(v.Name, p) {
						select {
						case ch <- msg:
						case <-ctx.Done():
							return
						}
					}
					if !follow {
						return
					}
					if len(p.Items) == 0 {
						select {
						case <-ctx.Done():
							return
						case <-time.After(500 * time.Millisecond):
						}
					}
					after := p.LastSeq
					p, err = c.GetEvents(ctx, proto.EventsRequest{After: &after, WaitS: min(15, i.Limits.MaxWaitS)})
				}
			})
		}
	}
	go func() {
		launch(configured)
		connected.Wait()
		relays, _ := s.Relays(ctx, configured)
		launch(relays)
		group.Wait()
		close(ch)
	}()
	for msg := range ch {
		send(w, msg)
		if flush() != nil {
			return
		}
	}
}
