package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

const taskUsage = "[kind[@version]] [-f file] [--in key=path] [--set key=value] [--mode call|batch|service] [--after handle] [--parent handle] [--label k=v] [--wait duration] [--run-id id] [--server name] [--exclude name] [--strategy strategy] [--spread] [--no-ref-rewrite]"

var usages = map[string]string{
	"run": taskUsage, "plan": taskUsage,
	"servers": "[--accept name]", "kinds": "", "kind": "kind[@version]",
	"ls":     "[--state state] [--kind kind] [--label k=v] [--server name]",
	"status": "handle...", "wait": "handle... [--timeout duration] [--any]", "cancel": "handle...",
	"result": "handle [--fetch none|auto|all|key,...] [-o dir]", "logs": "handle [--tail lines] [--follow]",
	"explain": "handle", "usage": "[--server name] [--since RFC3339]",
	"gc":     "[--uploads duration] [--task-files duration] [--server name | --all-servers [--include-relays]] [--dry-run]",
	"purge":  "(--server name | --all-servers [--include-relays]) [--cancel] [--delete outputs,tasks,data] [--label k=v] --yes",
	"events": "[--server name] [--task handle] [--sub name] [--wait duration | --follow]",
	"emit":   "server x.type [--task handle] [--data JSON]",
	"ui":     "[--listen 127.0.0.1:0] [--panel] [--exit-on-stdin-eof] [--allow-origin origin]",
	"mcp":    "",
	"files":  "ls|get|put|rm ...", "files ls": "server:[dir]", "files get": "server:path [local | -o path]",
	"files put": "local server:name", "files rm": "server:path | -r server:kind/tsk_id",
	"config": "show|add|remove|enable|disable ...", "config show": "[--effective]",
	"config add":    "name --url url [--key-env VAR | --key-cmd CMD | --key VAL | --key-stdin] [--ca-file PEM] [--client-cert PEM --client-key PEM] [--server-name DNS] [--proxy direct|env] [--disabled] [--replace [--clear-tls]]",
	"config remove": "name", "config enable": "name", "config disable": "name",
}

func (c *command) help() int {
	name := c.name
	if (name == "config" || name == "files") && len(c.args) > 0 {
		name += " " + c.args[0]
	}
	usage := "seancer [--json] [--quiet] <command> [options]\nCommands: " + strings.Join(slices.Sorted(maps.Keys(options)), ", ") + "\nUse seancer <command> --help for details."
	if name != "" {
		args, ok := usages[name]
		if !ok {
			return c.finish(nil, invalid("unknown command "+name))
		}
		usage = strings.TrimSpace("seancer "+name+" "+args) + " [--json] [--quiet]"
	}
	if c.text {
		fmt.Fprintln(c.out, "Usage:", usage)
		return 0
	}
	return c.finish(object{"command": name, "usage": usage}, nil)
}
