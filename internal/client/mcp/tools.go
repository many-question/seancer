package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/proto"
)

type Registry map[string]tool
type tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Schema      object `json:"inputSchema"`
	kind        string
}

func (r Registry) list() []tool {
	out := make([]tool, 0, len(r))
	for _, name := range slices.Sorted(maps.Keys(r)) {
		out = append(out, r[name])
	}
	return out
}

func define(name, description, required string, properties object) tool {
	return tool{Name: name, Description: description, Schema: object{"type": "object", "properties": properties, "required": strings.Fields(required), "additionalProperties": false}}
}

var normalize = regexp.MustCompile("[^a-zA-Z0-9]")

func New(purge bool, expose []string, catalog []proto.Kind) (Registry, error) {
	str := object{"type": "string", "minLength": 1}
	num := object{"type": "integer", "minimum": 0}
	flag := object{"type": "boolean"}
	obj := object{"type": "object"}
	list := object{"type": "array", "items": str}
	r := Registry{}
	add := func(name, description, required string, props object) {
		t := define("seancer_"+name, description, required, props)
		r[t.Name] = t
	}
	add("kinds", "List available task kinds and versions.", "", object{})
	add("kind", "Describe kind or kind@version.", "kind", object{"kind": str})
	add("servers", "Inspect servers. Pass an alias to accept an identity change.", "", object{"accept": str})
	add("plan", "Preview placement and uploads for a task or workflow.", "task", object{"task": obj})
	add("run", "Submit a task or workflow. Reuse run_id to recover a submission.", "task", object{"task": obj, "wait_s": num, "run_id": str})
	add("status", "Read task status without retries.", "handles", object{"handles": list})
	add("wait", "Wait for tasks, including eligible retries.", "handles", object{"handles": list, "timeout_s": num, "any": flag})
	add("result", "Read a terminal result and optionally fetch outputs.", "handle", object{"handle": str, "fetch": str, "out_dir": str})
	add("logs", "Read the last lines of the main log.", "handle", object{"handle": str, "tail": object{"type": "integer", "minimum": 0, "default": 200}})
	add("cancel", "Cancel tasks.", "handles", object{"handles": list})
	add("files", "List, get, put or remove server files.", "op ref", object{"op": str, "ref": str, "src": str, "dst": str})
	add("usage", "Read server usage.", "", object{"server": str})
	add("gc", "Clean old uploads or task files using duration thresholds.", "", object{"server": str, "uploads": str, "task_files": str, "dry_run": flag})
	add("events", "Read new events for a persistent subscription without retries.", "sub", object{"sub": str, "wait_s": num, "max": object{"type": "integer", "minimum": 1}, "task": str})
	add("emit", "Publish an x.* event.", "server type", object{"server": str, "type": str, "task": str, "data": object{}})
	add("explain", "Explain task placement.", "handle", object{"handle": str})
	if purge {
		add("purge", "Purge on one server or all servers. Files are retained unless explicitly selected.", "", object{"server": str, "all_servers": flag, "delete": list, "cancel": flag, "labels": obj})
	}
	counts := map[string]int{}
	for _, spec := range expose {
		k, _, err := pack.SplitKind(spec)
		if err != nil {
			return nil, err
		}
		counts[k]++
	}
	for _, spec := range expose {
		k, v, _ := pack.SplitKind(spec)
		var selected *proto.Kind
		for i := range catalog {
			candidate := &catalog[i]
			if candidate.Kind != k || v != nil && (candidate.Version == nil || *candidate.Version != *v) {
				continue
			}
			if selected != nil && (selected.Version == nil || candidate.Version == nil || *selected.Version != *candidate.Version) {
				return nil, fmt.Errorf("ambiguous version for %s", spec)
			}
			selected = candidate
		}
		if selected == nil {
			return nil, fmt.Errorf("kind unavailable: %s", spec)
		}
		name := "run_" + normalize.ReplaceAllString(k, "_")
		if selected.Version != nil {
			spec = k + "@" + *selected.Version
			if counts[k] > 1 {
				name += "_v" + normalize.ReplaceAllString(*selected.Version, "_")
			}
		}
		if _, exists := r[name]; exists {
			return nil, fmt.Errorf("duplicate tool name %s", name)
		}
		// The catalog permits either prose or a schema. Keep schema numbers exact.
		var params any = obj
		if raw := bytes.TrimSpace(selected.Params); len(raw) > 0 && raw[0] == '{' && json.Valid(raw) {
			params = selected.Params
		}
		t := define(name, "Run "+spec+". "+selected.Description, "", object{"params": params, "inputs": obj, "resources": obj, "mode": str, "labels": obj, "route": obj, "after": list, "parent": str, "wait_s": num, "run_id": str})
		t.kind = spec
		r[name] = t
	}
	return r, nil
}

func invalid(message string) object {
	return object{"ok": false, "exit_code": 2, "error_code": "invalid_request", "message": message}
}

func (r Registry) invoke(ctx context.Context, name string, args object, call Handler) object {
	t, ok := r[name]
	if !ok {
		return invalid("unknown or disabled tool " + name)
	}
	for _, key := range t.Schema["required"].([]string) {
		if _, ok := args[key]; !ok {
			return invalid("missing " + key)
		}
	}
	for key, v := range args {
		if key == "params" && t.kind != "" {
			continue
		}
		field, ok := t.Schema["properties"].(object)[key].(object)
		if !ok {
			return invalid("unknown argument " + key)
		}
		valid := true
		switch field["type"] {
		case "string":
			s, ok := v.(string)
			valid = ok && s != ""
		case "integer":
			n, ok := v.(json.Number)
			i, err := n.Int64()
			valid = ok && err == nil && i >= int64(field["minimum"].(int))
			args[key] = i
		case "boolean":
			_, valid = v.(bool)
		case "object":
			_, valid = v.(object)
		case "array":
			values, ok := v.([]any)
			valid = ok
			var ss []string
			for _, item := range values {
				s, ok := item.(string)
				if !ok || s == "" {
					valid = false
					break
				}
				ss = append(ss, s)
			}
			args[key] = ss
		}
		if !valid {
			return invalid("invalid " + key)
		}
	}
	if t.kind != "" {
		run := object{"task": args}
		for _, k := range []string{"wait_s", "run_id"} {
			if v, ok := args[k]; ok {
				run[k] = v
				delete(args, k)
			}
		}
		args["kind"] = t.kind
		return call(ctx, "run", run)
	}
	return call(ctx, strings.TrimPrefix(name, "seancer_"), args)
}
