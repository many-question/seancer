package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/proto"
)

func (c *command) report(ctx context.Context, res router.Result, name string, err error) object {
	h, t := res.Handles[name], res.Tasks[name]
	server, _, _ := strings.Cut(h, "/")
	p := res.Placement
	if tr, e := c.State.Tracked(ctx, h); e == nil {
		res.RunID = tr.RunID
		if p.Server == "" {
			if run, e := c.State.GetRun(ctx, tr.RunID); e == nil {
				json.Unmarshal(run.ExplainJSON, &p)
			}
		}
	}
	if p.Server != server {
		p.Server, p.PriceUnit, p.Reason = server, t.Quote.Price.Unit, ""
		if len(res.Attempts[name]) > 1 {
			p.Reason = "retry on " + server
		}
	}
	if t.ID != "" {
		p.Resources = t.Resources
	}
	attempts := []object{}
	for _, prev := range res.Attempts[name] {
		if prev != h {
			attempts = append(attempts, object{"handle": prev, "state": proto.Failed})
		}
	}
	attempts = append(attempts, object{"handle": h, "state": t.State})
	outputs := map[string]object{}
	data := object{"run_id": res.RunID, "handle": h, "version": t.Version, "kind": t.Kind, "kind_version": t.KindVersion,
		"mode": t.Mode, "state": t.State, "message": t.Message, "quote": t.Quote, "usage": t.Usage, "verdict": nil, "summary": nil, "outputs": outputs, "error": nil,
		"placement": object{"server": server, "strategy": p.Strategy, "price_unit": p.PriceUnit, "resources": p.Resources, "reason": p.Reason}, "attempts": attempts}
	if r := t.Result; r != nil {
		data["verdict"], data["summary"], data["error"] = r.Verdict, r.Summary, r.Error
		for k, path := range r.Outputs {
			outputs[k] = object{"ref": server + ":" + path}
		}
	}
	return response(data, err)
}

func (c *command) query(ctx context.Context, h string) (object, error) {
	name, id, _ := pack.Handle(h)
	r, err := c.connect(ctx, name)
	if err != nil {
		return nil, err
	}
	var t proto.Task
	if c.name == "cancel" {
		t, err = r.CancelTask(ctx, proto.CancelTaskRequest{ID: id})
	} else {
		t, err = r.GetTask(ctx, proto.GetTaskRequest{ID: id})
	}
	if err != nil {
		return nil, err
	}
	if c.name == "logs" {
		return c.logs(ctx, r, t)
	}
	data := c.report(ctx, router.Result{Handles: map[string]string{"": h}, Tasks: map[string]proto.Task{"": t}}, "", nil)
	if c.name == "result" {
		if router.TaskExitCode(t) == 4 {
			return data, &router.Error{Exit: 2, Code: "not_terminal", Message: h + " is still active"}
		}
		data["exit_code"] = router.TaskExitCode(t)
		err = c.fetch(ctx, r, t, data["outputs"].(map[string]object))
	}
	return data, err
}

func (c *command) tasks(ctx context.Context) (object, error) {
	if len(c.args) == 0 {
		return nil, invalid("expected task handle")
	}
	if c.name == "result" && c.has("fetch") && len(c.args) > 1 {
		c.flags["fetch"] = append(c.flags["fetch"], c.args[1:]...)
		c.args = c.args[:1]
	}
	if (c.name == "logs" || c.name == "result") && len(c.args) != 1 {
		return nil, invalid("expected one handle")
	}
	for _, h := range c.args {
		s, _, err := pack.Handle(h)
		if err != nil || !strings.HasPrefix(h, s+"/") || len(s) < 2 {
			return nil, invalid("invalid handle " + h)
		}
		if _, ok := c.Lookup(ctx, c.Config.Servers, s); !ok {
			return nil, invalid("unknown or disabled server " + s)
		}
	}
	items := make([]object, len(c.args))
	if c.name == "wait" {
		return c.wait(ctx, items)
	}
	var first error
	for i, h := range c.args {
		item, e := c.query(ctx, h)
		if len(items) == 1 {
			return item, e
		}
		if e != nil {
			item = response(object{"handle": h}, e)
			if first == nil || router.ExitCode(e) == 2 {
				first = e
			}
		}
		items[i] = item
	}
	return object{"tasks": items}, first
}

// For --any take a snapshot first so already finished tasks are compared
// by end time, and outstanding tasks still have a useful state in the reply.
func (c *command) wait(ctx context.Context, items []object) (object, error) {
	timeout, err := duration(c.get("timeout"), 1<<63-1)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	deadline := time.Now().Add(timeout)
	anyOne := c.has("any") && len(items) > 1
	type answer struct {
		i        int
		res      router.Result
		err      error
		canRetry bool
	}
	done := make(chan answer, len(items))
	collect := func(snapshot bool) (int, error) {
		for i, h := range c.args {
			go func() {
				d := max(time.Until(deadline), 0)
				if snapshot {
					d = 0
				}
				res, e := c.Wait(ctx, h, d)
				a := answer{i: i, res: res, err: e}
				if snapshot && timeout > 0 {
					probe, cancel := context.WithDeadline(ctx, deadline)
					a.canRetry = c.CanRetry(probe, res)
					cancel()
				}
				done <- a
			}()
		}
		exit := 0
		var first error
		var ended *time.Time
		for remaining := len(items) - 1; remaining >= 0; remaining-- {
			a := <-done
			item := c.report(ctx, a.res, "", a.err)
			items[a.i] = item
			code := router.ExitCode(a.err)
			if !item["ok"].(bool) {
				if first == nil || router.Priority(router.ExitCode(first), code) != router.ExitCode(first) {
					first = a.err
				}
				if !snapshot {
					cancel()
				}
				continue
			}
			if anyOne && code != 4 {
				t := a.res.Tasks[""]
				if a.canRetry {
					code = 4
				} else {
					if !snapshot {
						cancel()
						for range remaining {
							<-done
						}
						return code, first
					}
					if ended == nil || t.EndedAt != nil && t.EndedAt.Before(*ended) {
						exit = code
						ended = t.EndedAt
						if ended == nil {
							ended = new(time.Time)
						}
					}
					continue
				}
			}
			if ended == nil {
				exit = router.Priority(exit, code)
			}
		}
		return exit, first
	}
	exit := 4
	if anyOne {
		exit, err = collect(true)
	}
	if err == nil && exit == 4 && (!anyOne || timeout > 0) {
		exit, err = collect(false)
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return object{"ok": err == nil, "exit_code": exit, "tasks": items}, err
}

func (c *command) explain(ctx context.Context) (object, error) {
	if len(c.args) != 1 {
		return nil, invalid("expected one handle")
	}
	h := c.args[0]
	s, id, err := pack.Handle(h)
	if err != nil || h != s+"/"+id {
		return nil, invalid("invalid handle " + h)
	}
	p, err := c.Explain(ctx, h)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &router.Error{Exit: 2, Code: "not_found", Message: "no local placement for " + h}
	}
	if err != nil {
		return nil, err
	}
	return object{"handle": h, "placement": p}, nil
}
