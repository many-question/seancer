package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/mcp"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
)

func (c *command) serveMCP(ctx context.Context, out io.Writer, version string) int {
	cfg := c.Config.MCP
	var catalog []proto.Kind
	if len(cfg.ExposeKinds) > 0 {
		names, err := c.names(ctx)
		if err != nil {
			return c.finish(nil, invalid(err))
		}
		for _, name := range names {
			r, err := c.connect(ctx, name)
			if err != nil {
				return c.finish(nil, invalid(err))
			}
			list, err := r.Kinds(ctx)
			if err != nil {
				return c.finish(nil, invalid(err))
			}
			catalog = append(catalog, list.Items...)
		}
	}
	registry, err := mcp.New(cfg.AllowPurge, cfg.ExposeKinds, catalog)
	if err != nil {
		return c.finish(nil, invalid(err))
	}
	if err = registry.Serve(ctx, os.Stdin, out, version, c.callTool); err != nil {
		return c.finish(nil, err)
	}
	return 0
}

// Each invocation has its own arguments and shares the router and SQLite store.
func (c *command) callTool(ctx context.Context, name string, a object) (object, func() error) {
	r := *c.Router
	r.LimitCallWait = true
	cmd := &command{Router: &r, name: name, flags: map[string][]string{}, stderr: c.stderr}
	result := cmd.result(cmd.tool(ctx, a))
	return result, cmd.afterWrite
}

func (c *command) tool(ctx context.Context, a object) (object, error) {
	str := func(k string) string { s, _ := a[k].(string); return s }
	set := func(k, v string) {
		if v != "" {
			c.flags[k] = []string{v}
		}
	}
	budget := func(key string) time.Duration {
		limit := time.Duration(c.Config.MCP.MaxWait)
		if seconds, ok := a[key].(int64); ok && seconds <= int64(limit/time.Second) {
			return time.Duration(seconds) * time.Second
		}
		return limit
	}
	for _, key := range []string{"server", "accept", "fetch", "uploads", "task_files", "any", "dry_run", "all_servers", "cancel"} {
		flag := strings.ReplaceAll(key, "_", "-")
		if a[key] == true {
			set(flag, "true")
		} else {
			set(flag, str(key))
		}
	}
	switch c.name {
	case "kind":
		c.args = []string{str("kind")}
	case "plan", "run":
		if c.name == "run" {
			c.runID = str("run_id")
			if c.runID == "" {
				id, err := idgen.Run()
				if err != nil {
					return nil, err
				}
				c.runID = id
			}
		}
		req, err := c.parseRequest(router.Request{RunID: c.runID, Wait: budget("wait_s"), LimitCallWait: true}, a["task"].(object))
		if err != nil {
			return nil, err
		}
		return c.submitRequest(ctx, req)
	case "status", "cancel", "wait":
		c.args = a["handles"].([]string)
		if c.name == "wait" {
			set("timeout", budget("timeout_s").String())
		}
	case "result", "explain", "logs":
		c.args = []string{str("handle")}
		set("o", str("out_dir"))
		if c.name == "logs" {
			tail, ok := a["tail"].(int64)
			if !ok {
				tail = 200
			}
			set("tail", fmt.Sprint(tail))
			data, err := c.tasks(ctx)
			if err == nil {
				data["handle"], data["text"] = c.args[0], data["log"]
			}
			return data, err
		}
	case "files":
		c.args = []string{str("op"), str("ref")}
		if str("op") == "put" && str("src") != "" {
			c.args = []string{"put", str("src"), str("ref")}
		}
		if str("op") == "get" {
			set("o", str("dst"))
		}
	case "emit":
		c.args = []string{str("server"), str("type")}
		set("task", str("task"))
		if v, ok := a["data"]; ok {
			b, err := json.Marshal(v)
			if err != nil {
				return nil, invalid(err)
			}
			set("data", string(b))
		}
	case "events":
		set("sub", str("sub"))
		set("task", str("task"))
		set("wait", budget("wait_s").String())
		limit, _ := a["max"].(int64)
		batch := eventBatch{limit: limit, items: []serverEvent{}}
		err := c.readEvents(ctx, &batch)
		if err != nil {
			return nil, err
		}
		data := object{"events": batch.items}
		if len(batch.gaps) > 0 {
			data["gaps"] = batch.gaps
		}
		return data, nil
	case "purge":
		set("yes", "true")
		files, _ := a["delete"].([]string)
		_, labeled := a["labels"]
		for _, file := range files {
			if strings.Contains(file, ",") {
				return nil, invalid("invalid purge target")
			}
			if labeled && file == "data" {
				return nil, invalid("cannot delete data with labels")
			}
		}
		set("delete", strings.Join(files, ","))
		labels, _ := a["labels"].(object)
		for k, v := range labels {
			s, ok := v.(string)
			if !ok || strings.Contains(k, "=") {
				return nil, invalid("invalid purge label")
			}
			c.flags["label"] = append(c.flags["label"], k+"="+s)
		}
	}
	return c.execute(ctx)
}
