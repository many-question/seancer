// Package cli implements the non-interactive seancer command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/client/ui"
	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
)

type object = map[string]any
type connection struct {
	remote remote
	err    error
}
type command struct {
	probes map[string]connection
	*router.Router
	name        string
	args        []string
	flags       map[string][]string
	out, stderr io.Writer
	text        bool
	runID       string
	afterWrite  func() error
}

const submitFlags = "f in set mode after parent label wait run-id server exclude strategy no-ref-rewrite"

var options = map[string]string{
	"ui": "listen panel exit-on-stdin-eof allow-origin", "mcp": "", "run": submitFlags, "plan": submitFlags, "servers": "accept", "kinds": "", "kind": "",
	"status": "", "wait": "timeout any", "result": "fetch o", "logs": "tail follow", "explain": "", "emit": "task data", "cancel": "",
	"ls": "state kind label server", "files": "o", "usage": "server since", "gc": "server uploads task-files dry-run",
	"purge": "server all-servers cancel delete label yes", "events": "sub wait task server follow", "config": "effective url key-env key-cmd key key-stdin disabled replace",
}

func invalid(v any) error            { return &router.Error{Exit: 2, Code: "bad_request", Message: fmt.Sprint(v)} }
func (c *command) has(k string) bool { return len(c.flags[k]) > 0 }
func (c *command) get(k string) string {
	if c.has(k) {
		return c.flags[k][0]
	}
	return ""
}
func (c *command) parse(args []string) error {
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		if c.name == "" && (a == "-version" || a == "--version") {
			c.name = "--version"
			continue
		}
		if !strings.HasPrefix(a, "-") {
			if c.name == "" {
				c.name = a
			} else {
				c.args = append(c.args, a)
			}
			continue
		}
		if a == "--" {
			c.args = append(c.args, args...)
			break
		}
		k, v, inline := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if inline && c.name == "config" {
			a = "--" + k
		}
		if k == "-f" || k == "-o" {
			k = k[1:]
		}
		if k == "json" || k == "quiet" {
			if inline {
				return invalid(a)
			}
			c.flags[k] = []string{"true"}
			continue
		}
		if !slices.Contains(strings.Fields(options[c.name]), k) {
			return invalid("unknown option " + a)
		}
		if slices.Contains(strings.Fields("any follow no-ref-rewrite dry-run all-servers cancel yes effective panel exit-on-stdin-eof key-stdin disabled replace"), k) {
			if inline {
				return invalid(a)
			}
			v = "true"
		} else if !inline {
			if len(args) == 0 || strings.HasPrefix(args[0], "--") {
				return invalid("missing value for " + a)
			}
			v = args[0]
			args = args[1:]
		}
		if v == "" || c.has(k) && !slices.Contains(strings.Fields("in set after label exclude fetch allow-origin"), k) {
			return invalid("invalid or repeated option " + a)
		}
		c.flags[k] = append(c.flags[k], v)
	}
	if c.name == "--version" && len(c.args) == 0 {
		return nil
	}
	if _, ok := options[c.name]; !ok {
		return invalid("expected command: " + strings.Join(slices.Sorted(maps.Keys(options)), ", "))
	}
	return nil
}

// Run executes one invocation and returns its process exit code.
func Run(ctx context.Context, args []string, out, stderr io.Writer, tty bool, version, commit string) int {
	c := &command{Router: &router.Router{}, flags: map[string][]string{}, out: out, stderr: stderr, text: tty && !slices.Contains(args, "--json")}
	err := c.parse(args)
	if err == nil && c.name == "--version" {
		if c.text {
			fmt.Fprintf(out, "seancer %s (commit %s)\n", version, commit)
			return 0
		}
		return c.finish(object{"version": version, "commit": commit}, nil)
	}
	if c.name == "mcp" {
		c.out = stderr
		if len(c.args) > 0 {
			err = invalid("unexpected mcp argument")
		}
	}
	if c.name == "run" {
		c.runID = c.get("run-id")
		if c.runID == "" {
			var e error
			c.runID, e = idgen.Run()
			if e != nil {
				return c.finish(nil, e)
			}
		}
	}
	if err != nil {
		return c.finish(nil, err)
	}
	cfg, err := config.Load()
	if err != nil {
		return c.finish(nil, invalid(err))
	}
	c.Config = cfg
	if c.name == "config" {
		return c.finish(c.configure(os.Stdin))
	}
	c.State, err = state.Open(ctx, cfg.Client.StateDir)
	if err != nil {
		return c.finish(nil, err)
	}
	defer c.State.Close()
	if c.name == "ui" {
		if len(c.args) > 0 {
			return c.finish(nil, invalid("unexpected ui argument"))
		}
		var in io.Reader
		if c.has("exit-on-stdin-eof") {
			in = os.Stdin
		}
		if err := ui.Serve(ctx, c.Router, c.get("listen"), c.has("panel"), c.has("json"), in, out, c.flags["allow-origin"]...); err != nil {
			return c.finish(nil, invalid(err))
		}
		return 0
	}
	if c.name == "mcp" {
		return c.serveMCP(ctx, out, version)
	}
	data, err := c.execute(ctx)
	if c.has("follow") && (err == nil || ctx.Err() == context.Canceled) || c.name == "events" && err == nil {
		return 0
	}
	return c.finish(data, err)
}

func (c *command) execute(ctx context.Context) (object, error) {
	switch c.name {
	case "run", "plan":
		return c.submit(ctx)
	case "status", "wait", "result", "logs", "cancel":
		return c.tasks(ctx)
	case "files":
		return c.files(ctx)
	case "explain":
		return c.explain(ctx)
	case "emit":
		return c.emit(ctx)
	case "events":
		return nil, c.readEvents(ctx, nil)
	default:
		return c.servers(ctx)
	}
}

func response(data object, err error) object {
	if data == nil {
		data = object{}
	}
	exit := router.ExitCode(err)
	data["exit_code"] = exit
	ok := err == nil || data["handle"] != nil && (exit == 1 || exit == 4 || exit == 6 || exit == 7)
	data["ok"] = ok
	if err != nil {
		var re *router.Error
		var ae *api.APIError
		code, msg := "client_error", err.Error()
		switch {
		case errors.As(err, &re):
			code, msg = re.Code, re.Message
		case errors.Is(err, state.ErrInstanceChanged):
			code = "instance_changed"
		case errors.Is(err, state.ErrFilterChanged):
			code = "filter_changed"
			data["exit_code"] = 2
		case errors.As(err, &ae):
			code = string(ae.ErrorResponse.Error.Code)
			if ae.StatusCode == 400 && ae.ErrorResponse.Error.Code == proto.BadRequest {
				data["exit_code"] = 2
			}
		}
		if !ok || code == "retry_stopped" {
			data["error_code"], data["message"] = code, msg
		}
	}
	return data
}

func (c *command) result(data object, err error) object {
	if err != nil || data == nil || data["exit_code"] == nil {
		data = response(data, err)
	}
	if c.runID != "" {
		data["run_id"] = c.runID
	}
	return data
}

func (c *command) finish(data object, err error) int {
	data = c.result(data, err)
	if c.text {
		if log, ok := data["log"].(string); ok {
			fmt.Fprint(c.out, log)
		} else {
			for _, k := range slices.Sorted(maps.Keys(data)) {
				v := data[k]
				if v == nil || k == "ok" || k == "exit_code" {
					continue
				}
				if s, ok := v.(string); ok {
					fmt.Fprintln(c.out, k, s)
					continue
				}
				b, _ := json.MarshalIndent(v, "  ", "  ")
				fmt.Fprintln(c.out, k, string(b))
			}
		}
	} else if json.NewEncoder(c.out).Encode(data) != nil {
		return 5
	}
	return data["exit_code"].(int)
}

func duration(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	if s == "inf" {
		return 1<<63 - 1, nil
	}
	if d, e := time.ParseDuration(s); e == nil && d >= 0 {
		return d, nil
	}
	var d config.Duration
	if err := d.UnmarshalText([]byte(s)); err != nil {
		return 0, invalid(err)
	}
	return time.Duration(d), nil
}

type remote struct {
	*api.Client
	name string
	info proto.Info
}

func (c *command) connect(ctx context.Context, name string) (remote, error) {
	if p, ok := c.probes[name]; ok {
		return p.remote, p.err
	}
	if s, ok := c.Lookup(ctx, c.Config.Servers, name); ok {
		token, err := s.Token(ctx)
		if err != nil {
			return remote{}, invalid(err)
		}
		r := remote{Client: api.New(s.URL, token, c.Transport), name: name}
		r.info, err = r.Info(ctx)
		if err != nil {
			return r, err
		}
		return r, c.Bind(ctx, s, r.info, c.get("accept") == name)
	}
	return remote{}, invalid("unknown or disabled server " + name)
}

func (c *command) names(ctx context.Context) ([]string, error) {
	var names []string
	if name := c.get("server"); name != "" {
		if _, ok := c.Lookup(ctx, c.Config.Servers, name); ok {
			names = append(names, name)
		}
	} else {
		// Keep bulk deletion scoped to the explicitly configured nodes.
		discover := c.name != "purge" && c.name != "gc"
		c.probes = map[string]connection{}
		for _, s := range c.Config.Servers {
			if s.Disabled {
				continue
			}
			names = append(names, s.Name)
			if discover && s.Discover() {
				r, e := c.connect(ctx, s.Name)
				c.probes[s.Name] = connection{r, e}
			}
		}
		if discover {
			relays, err := c.Relays(ctx, c.Config.Servers)
			if err != nil {
				return nil, err
			}
			for _, s := range relays {
				names = append(names, s.Name)
			}
		}
	}
	if c.has("accept") && !slices.Contains(names, c.get("accept")) || c.has("server") && len(names) == 0 {
		return nil, invalid("unknown server")
	}
	if len(names) == 0 {
		return nil, &router.Error{Exit: 3, Code: "no_server", Message: "no enabled servers"}
	}
	return names, nil
}
