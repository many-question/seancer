package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/proto"
)

func assign(m object, path []string, v any) error {
	for i, k := range path {
		if k == "" {
			return invalid("empty path component")
		}
		if i == len(path)-1 {
			m[k] = v
			return nil
		}
		if _, exists := m[k]; !exists {
			m[k] = object{}
		}
		next, ok := m[k].(object)
		if !ok {
			return invalid("expected mapping for " + k)
		}
		m = next
	}
	return nil
}
func decode(v, dst any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

func extensions(m object) (proto.Extensions, error) {
	var ext proto.Extensions
	for k, v := range m {
		if strings.HasPrefix(k, "x-") {
			b, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			if ext == nil {
				ext = proto.Extensions{}
			}
			ext[k] = b
			delete(m, k)
		}
	}
	return ext, nil
}

func (c *command) task(m object) (proto.TaskRequest, error) {
	var t proto.TaskRequest
	if len(c.args) > 0 {
		m["kind"] = c.args[0]
	}
	for _, k := range []string{"mode", "parent"} {
		if c.has(k) {
			m[k] = c.get(k)
		}
	}
	if c.has("after") {
		m["after"] = c.flags["after"]
	}
	for _, opt := range []string{"in", "label", "set"} {
		for _, kv := range c.flags[opt] {
			k, s, ok := strings.Cut(kv, "=")
			if !ok {
				return t, invalid("expected name=value")
			}
			var v any = s
			p := []string{"inputs", k}
			if opt == "label" {
				p[0] = "labels"
			}
			if opt == "set" {
				p = strings.Split(k, ".")
				if len(p) == 1 || !slices.Contains([]string{"params", "resources", "labels", "inputs"}, p[0]) {
					p = append([]string{"params"}, p...)
				}
				v = scalar(s)
				if len(p) == 2 && p[0] == "resources" {
					alias := map[string]string{"memory": "memory_mb", "memory_mb": "memory", "max_runtime": "max_runtime_s", "max_runtime_s": "max_runtime"}
					if res, ok := m["resources"].(object); ok && alias[p[1]] != "" {
						delete(res, alias[p[1]])
					}
				}
			}
			if err := assign(m, p, v); err != nil {
				return t, err
			}
		}
	}
	if raw, exists := m["resources"]; exists {
		res, ok := raw.(object)
		if !ok {
			return t, invalid("expected resources mapping")
		}
		for k, v := range res {
			var n int64
			var err error
			target := k
			switch k {
			case "memory":
				target = "memory_mb"
				n, err = proto.ParseMemoryMB(fmt.Sprint(v))
			case "max_runtime":
				target = "max_runtime_s"
				n, err = proto.ParseSeconds(fmt.Sprint(v))
			case "cpu", "memory_mb", "max_runtime_s":
				n, err = proto.ParseSeconds(fmt.Sprint(v) + "s")
			default:
				return t, invalid("invalid resource " + k)
			}
			if err != nil {
				return t, invalid(err)
			}
			if target != k {
				if _, exists := res[target]; exists {
					return t, invalid("conflicting " + k)
				}
				delete(res, k)
			}
			res[target] = n
		}
	}
	ext, err := extensions(m)
	if err != nil {
		return t, invalid(err)
	}
	t.Extensions = ext
	if err := decode(m, &t); err != nil {
		return t, invalid(err)
	}
	return t, nil
}

func (c *command) request() (router.Request, error) {
	req := router.Request{RunID: c.runID, NoRefRewrite: c.has("no-ref-rewrite")}
	if len(c.args) > 1 {
		return req, invalid("expected at most one kind")
	}
	m := object{}
	var err error
	if c.has("f") {
		b, e := os.ReadFile(c.get("f"))
		if e != nil {
			return req, invalid(e)
		}
		m, err = parseFile(b)
		if err != nil {
			return req, invalid(err)
		}
	}
	req, err = c.parseRequest(req, m)
	if err != nil {
		return req, err
	}
	if req.Task.Mode == proto.Call {
		req.Wait = 1<<63 - 1
	} else {
		req.Wait, err = duration(c.get("wait"), time.Duration(c.Config.Client.DefaultWait))
	}
	return req, err
}

func (c *command) parseRequest(req router.Request, m object) (router.Request, error) {
	var err error
	if route, ok := m["route"]; ok {
		if err = decode(route, &req.Route); err != nil {
			return req, invalid(err)
		}
		delete(m, "route")
	}
	req.Route.Spread = req.Route.Spread || c.has("spread")
	if c.has("server") {
		req.Route.Server = c.get("server")
	}
	if c.has("strategy") {
		req.Route.Strategy = c.get("strategy")
	}
	if c.has("exclude") {
		req.Route.Exclude = strings.Split(strings.Join(c.flags["exclude"], ","), ",")
	}
	if raw, exists := m["tasks"]; exists {
		req.Extensions, err = extensions(m)
		if err != nil {
			return req, invalid(err)
		}
		tasks, ok := raw.(object)
		if !ok || len(tasks) == 0 || len(m) != 1 || len(c.args) > 0 {
			return req, invalid("expected nonempty workflow")
		}
		req.Tasks = map[string]proto.TaskRequest{}
		for name, v := range tasks {
			child, ok := v.(object)
			if !ok {
				return req, invalid("expected task " + name)
			}
			req.Tasks[name], err = c.task(child)
			if err != nil {
				return req, err
			}
		}
	} else {
		req.Task, err = c.task(m)
		if err != nil {
			return req, err
		}
	}
	return req, nil
}

func (c *command) submit(ctx context.Context) (object, error) {
	req, err := c.request()
	if err != nil {
		return nil, err
	}
	return c.submitRequest(ctx, req)
}

func (c *command) submitRequest(ctx context.Context, req router.Request) (object, error) {
	if c.name == "plan" {
		p, e := c.Plan(ctx, req)
		if p.Spread != nil {
			return object{"placements": p.Spread.Placements, "uploads_by_server": p.Spread.UploadsByServer, "task_servers": p.Spread.TaskServers}, e
		}
		data := object{"placement": p}
		for _, candidate := range p.Candidates {
			if candidate.Server == p.Server {
				data["uploads"] = candidate.Uploads.Items
				break
			}
		}
		return data, e
	}
	res, err := c.Router.Run(ctx, req)
	if len(res.Pending) > 0 {
		items := map[string]object{}
		for name, h := range res.Handles {
			if t := res.Tasks[name]; t.ID != "" {
				item := c.report(ctx, res, name, nil)
				item["exit_code"] = router.TaskExitCode(t)
				items[name] = item
			} else {
				items[name] = object{"handle": h}
			}
		}
		return object{"partial": true, "tasks": items, "pending": res.Pending, "failed_server": res.FailedServer}, err
	}
	if e, ok := err.(*router.Error); ok && e.Code == "not_found" && len(res.Handles) > 0 {
		err = &router.Error{Exit: 5, Code: "idempotency_deleted", Message: "previously accepted task is no longer available"}
	}
	if len(res.Handles) == 0 {
		return object{"placement": res.Placement}, err
	}
	if _, single := res.Handles[""]; single {
		return c.report(ctx, res, "", err), nil
	}
	items := map[string]object{}
	exit := 0
	for name := range res.Handles {
		t := res.Tasks[name]
		item := c.report(ctx, res, name, res.Errors[name])
		code := router.TaskExitCode(t)
		item["exit_code"] = code
		exit = router.Priority(exit, code)
		items[name] = item
	}
	data := object{"tasks": items, "exit_code": exit, "ok": true}
	if code := router.ExitCode(err); code == 2 || code == 3 || code == 5 {
		return data, err
	}
	return data, nil
}
