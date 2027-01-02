package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

const usage = `seancer-ops [--fleet PATH] [--json] COMMAND
  status | pdk list [--node NODE]
  service status [--node NODE | --all]
  service reload (--node NODE | --all)
  drain on [--reason TEXT] [--node NODE | --all]
  drain off [--node NODE | --all]
  user credit USER add|sub|set AMOUNT [--node NODE]
  user budget USER [--cap N|default] [--refill-amount N|default] [--period-s N|default] [--node NODE]
  user show USER | user limits USER [--cpu N|default] [--memory-mb N|default] [--node NODE]
  user list | user create USER [--quota SIZE] | user enable|disable USER [--node NODE]
  key list USER | key create USER [--desc TEXT] | key revoke ID_OR_PREFIX [--node NODE]
  quota set USER SIZE_OR_DEFAULT [--node NODE | --all]
  service start|stop|restart (--node NODE | --all) [--force]
  logs NODE [--lines 100]
  deploy bin FILE | deploy adapter DIR [--with-manifest]
      (--node NODE | --all) [--restart] [--force]
  ui [--listen 127.0.0.1:0] [--panel] [--exit-on-stdin-eof]`

type invocation struct {
	Options
	action, file, listen string
	panel, eof           bool
}

func parse(args []string) (invocation, error) {
	var c invocation
	var pos []string
	values := map[string]*string{"reason": &c.Reason, "cap": &c.Cap, "refill-amount": &c.Refill, "period-s": &c.Period, "cpu": &c.CPU, "memory-mb": &c.MemoryMB, "fleet": &c.file, "node": &c.Node, "quota": &c.Quota, "desc": &c.Desc, "listen": &c.listen}
	flags := map[string]*bool{"all": &c.All, "force": &c.Force, "restart": &c.Restart, "with-manifest": &c.WithManifest, "panel": &c.panel, "exit-on-stdin-eof": &c.eof}
	seen := map[string]bool{}
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		if a == "--json" {
			continue
		}
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
			continue
		}
		k, v, inline := strings.Cut(a[2:], "=")
		if seen[k] {
			return c, errors.New("repeated option --" + k)
		}
		seen[k] = true
		if b := flags[k]; b != nil && !inline {
			*b = true
			continue
		}
		if values[k] == nil && k != "lines" {
			return c, errors.New("invalid option --" + k)
		}
		if !inline && len(args) > 0 && !strings.HasPrefix(args[0], "--") {
			v = args[0]
			args = args[1:]
		}
		if v == "" {
			return c, errors.New("missing value for --" + k)
		}
		if k == "lines" {
			n, e := strconv.Atoi(v)
			if e != nil || n < 1 {
				return c, errors.New("invalid line count")
			}
			c.Lines = n
		} else {
			*values[k] = v
		}
	}
	if len(pos) == 0 {
		return c, errors.New(usage)
	}
	c.action = pos[0]
	pos = pos[1:]
	if c.action != "ui" && c.action != "status" && c.action != "logs" && len(pos) > 0 {
		c.action += " " + pos[0]
		pos = pos[1:]
	}
	allowed := "node"
	switch c.action {
	case "ui":
		allowed = "listen panel exit-on-stdin-eof"
	case "status", "pdk list", "user list":
	case "service status", "service reload", "drain off":
		allowed += " all"
	case "drain on":
		allowed += " all reason"
	case "service start", "service stop", "service restart":
		allowed += " all force"
	case "logs":
		if len(pos) != 1 {
			return c, errors.New(usage)
		}
		allowed = "lines"
		c.Node = pos[0]
		pos = nil
	case "deploy bin", "deploy adapter":
		if len(pos) != 1 {
			return c, errors.New(usage)
		}
		c.Path = pos[0]
		pos = nil
		allowed += " all restart force"
		if c.action == "deploy adapter" {
			allowed += " with-manifest"
		}
	case "quota set":
		if len(pos) != 2 {
			return c, errors.New(usage)
		}
		c.User, c.Quota = pos[0], pos[1]
		pos = nil
		allowed += " all"
	case "user credit":
		if len(pos) != 3 {
			return c, errors.New(usage)
		}
		c.User, c.Op, c.Amount = pos[0], pos[1], pos[2]
		pos = nil
	case "user budget", "user limits", "user show", "user create", "user enable", "user disable", "key list", "key create", "key revoke":
		if len(pos) != 1 {
			return c, errors.New(usage)
		}
		c.User = pos[0]
		pos = nil
		if c.action == "user budget" {
			allowed += " cap refill-amount period-s"
		}
		if c.action == "user limits" {
			allowed += " cpu memory-mb"
		}
		if c.action == "user create" {
			allowed += " quota"
		}
		if c.action == "key create" {
			allowed += " desc"
		}
	default:
		return c, errors.New(usage)
	}
	if len(pos) > 0 {
		return c, errors.New(usage)
	}
	for k := range seen {
		if k != "fleet" && !slices.Contains(strings.Fields(allowed), k) {
			return c, errors.New("unexpected option --" + k)
		}
	}
	return c, nil
}

func Run(ctx context.Context, args []string, in io.Reader, out io.Writer, tty bool, runner Runner) int {
	if slices.Contains(args, "--help") || slices.Equal(args, []string{"-h"}) {
		fmt.Fprintln(out, usage)
		return 0
	}
	machine := !tty || slices.Contains(args, "--json")
	failure := func(err error) int {
		if machine {
			json.NewEncoder(out).Encode(object{"ok": false, "error": err.Error()})
		} else {
			fmt.Fprintln(out, err)
		}
		return 2
	}
	c, err := parse(args)
	if err != nil {
		return failure(err)
	}
	fleet, err := Load(c.file)
	if err != nil {
		return failure(err)
	}
	m := Manager{Fleet: fleet, Runner: runner}
	if c.action == "ui" {
		if !c.eof {
			in = nil
		}
		if err = m.Serve(ctx, c.listen, c.panel, machine, in, out); err != nil {
			return failure(err)
		}
		return 0
	}
	result, err := m.Execute(ctx, c.action, c.Options)
	if err != nil {
		return failure(err)
	}
	if machine {
		if json.NewEncoder(out).Encode(result) != nil {
			return 1
		}
	} else {
		table(out, c.action, result)
	}
	if !result.OK {
		return 1
	}
	return 0
}

func display(v any) any {
	if v == nil {
		return "—"
	}
	return v
}

func table(out io.Writer, action string, res Result) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	defer w.Flush()
	headers := map[string]string{
		"user list": "USER\tDISABLED\tQUOTA BYTES\tACTIVE KEYS\tCREATED",
		"key list":  "KEY ID\tPREFIX\tDESCRIPTION\tCREATED\tSTATUS",
		"pdk list":  "PDK\tEXISTS\tFILES\tREAD ONLY\tVARIANTS / CORNERS",
	}
	status := action == "status" || action == "service status"
	if status {
		fmt.Fprintln(w, "NODE\tROLE\tSTATE\tDRAINING\tRUNNING\tQUEUED\tFREE BYTES\tSHA256\tVERSION\tMS\tDETAIL")
	} else if h := headers[action]; h != "" {
		fmt.Fprintln(w, "NODE\t"+h)
	} else if action != "logs" {
		fmt.Fprintln(w, "NODE\tRESULT\tDETAIL")
	}
	for _, r := range res.Results {
		if status {
			d, _ := r.Data.(object)
			svc, _ := d["systemd"].(object)
			admin, _ := d["admin"].(object)
			fmt.Fprintf(w, "%s\t%s\t%v\t%v\t%v\t%v\t%v\t%v\t%v\t%d\t%s\n", r.Node, r.Role, display(svc["active_state"]), display(admin["draining"]), display(admin["running"]), display(admin["queued"]), display(admin["free_bytes"]), display(d["sha12"]), display(d["version"]), r.Elapsed, r.Error)
			continue
		}
		if !r.OK {
			fmt.Fprintf(w, "%s\tFAILED\t%s\n", r.Node, r.Error)
			continue
		}
		switch data := r.Data.(type) {
		case string:
			fmt.Fprint(out, data)
		case []object:
			if len(data) == 0 {
				fmt.Fprintf(w, "%s\t—\n", r.Node)
			}
			for _, v := range data {
				switch action {
				case "user list":
					quota := v["quota_bytes"]
					if quota == nil {
						quota = "default"
					}
					fmt.Fprintf(w, "%s\t%v\t%v\t%v\t%v\t%v\n", r.Node, v["username"], v["disabled"], quota, v["active_keys"], v["created_at"])
				case "key list":
					fmt.Fprintf(w, "%s\t%v\t%v\t%q\t%v\t%v\n", r.Node, v["key_id"], v["key_prefix"], v["description"], v["created_at"], v["status"])
				case "pdk list":
					fmt.Fprintf(w, "%s\t%v\t%v\t%v\t%v\t%v\n", r.Node, v["name"], v["exists"], display(v["file_count"]), display(v["read_only"]), v["corners"])
				}
			}
		default:
			detail := ""
			if data != nil {
				b, _ := json.Marshal(data)
				detail = string(b)
			}
			fmt.Fprintf(w, "%s\tOK\t%s\n", r.Node, detail)
		}
	}
}
