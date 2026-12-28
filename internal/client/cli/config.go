package cli

import (
	"bufio"
	"io"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/client/config"
)

func (c *command) configure(stdin io.Reader) (object, error) {
	file, err := config.UserConfigPath()
	if err != nil {
		return nil, err
	}
	show := slices.Equal(c.args, []string{"show"})
	add := len(c.args) == 2 && c.args[0] == "add"
	for flag := range c.flags {
		if flag == "json" || flag == "quiet" || show && flag == "effective" || add && flag != "effective" {
			continue
		}
		return nil, invalid("unexpected option --" + flag)
	}
	if show {
		project, err := config.ProjectConfigPath()
		return object{"config": c.Config, "user_config_path": file, "project_config_path": project}, err
	}
	if len(c.args) != 2 {
		return nil, invalid("expected config show or config add/remove/enable/disable <name>")
	}
	op, name := c.args[0], c.args[1]
	rows := make([]config.ServerUpdate, 0, len(c.Config.Servers)+1)
	index := -1
	for i, v := range c.Config.Servers {
		if v.Name == name {
			index = i
		}
		rows = append(rows, config.ServerUpdate{Name: v.Name, URL: v.URL, Disabled: v.Disabled, KeepSecret: true})
	}
	if !add && index < 0 {
		return nil, invalid("unknown server")
	}
	result := object{"user_config_path": file}
	switch op {
	case "add":
		if !c.has("url") {
			return nil, invalid("config add requires --url")
		}
		if c.has("clear-tls") && index < 0 {
			return nil, invalid("--clear-tls requires replacing an existing server")
		}
		if index >= 0 && !c.has("replace") {
			return nil, invalid("server already exists, use --replace")
		}
		sources := 0
		for _, k := range []string{"key-env", "key-cmd", "key", "key-stdin"} {
			if c.has(k) {
				sources++
			}
		}
		if sources > 1 || sources == 0 && index < 0 {
			return nil, invalid("specify one credential source")
		}
		row := config.ServerUpdate{
			Name: name, URL: c.get("url"), Disabled: c.has("disabled"),
			KeyEnv: c.get("key-env"), KeyCmd: c.get("key-cmd"), Key: c.get("key"),
			KeepSecret: sources == 0, CLI: true,
			CAFile: c.get("ca-file"), ClientCert: c.get("client-cert"), ClientKey: c.get("client-key"),
			ServerName: c.get("server-name"), Proxy: c.get("proxy"), ClearTLS: c.has("clear-tls"),
		}
		if c.has("key-stdin") {
			line, e := bufio.NewReader(stdin).ReadString('\n')
			row.Key = strings.TrimSpace(line)
			if e != nil && e != io.EOF || row.Key == "" {
				return nil, invalid("expected a non-empty key on stdin")
			}
		}
		if index < 0 {
			index = len(rows)
			rows = append(rows, row)
		} else {
			rows[index] = row
		}
	case "remove":
		rows = slices.Delete(rows, index, index+1)
		result["removed"] = name
	case "enable", "disable":
		rows[index].Disabled = op == "disable"
	default:
		return nil, invalid("unknown config command")
	}
	if op != "remove" {
		v, e := rows[index].Resolve(c.Config.Servers)
		if e != nil {
			return nil, invalid(e)
		}
		result["server"] = v.Redacted()
	}
	if err = config.SaveUserServers(file, rows); err != nil {
		return nil, invalid(err)
	}
	return result, nil
}
