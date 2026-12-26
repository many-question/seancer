// Package ops manages a declared fleet over existing OpenSSH connections.
package ops

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"

	"github.com/many-question/seancer/internal/configutil"
)

type Fleet struct {
	Meta struct {
		Name         string
		Entry        string
		RollingOrder []string `toml:"rolling_order"`
	} `toml:"fleet"`
	Nodes []Node
}

type Node struct {
	Name, Role, SSH string
	SudoSSH         string `toml:"sudo_ssh"`
	Scope           string `toml:"systemd_scope"`
	Service         string `toml:"service_name"`
	Bin             string `toml:"seancerd_bin"`
	Config          string `toml:"config_path"`
	Env             string `toml:"env_file"`
	Data            string `toml:"data_root"`
	Adapter         string `toml:"adapter_dir"`
	PDKs            string `toml:"pdks_file"`
	PDKRoot         string `toml:"pdks_root"`
	Label           string `toml:"selinux_bin_type"`
	Spectre         string `toml:"spectre_bin"`
	LogFile         string `toml:"log_file"`
}

var alias = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.@-]*$`)
var remotePath = regexp.MustCompile(`^/[a-zA-Z0-9_./+@-]+$`)

func Load(file string) (Fleet, error) {
	var f Fleet
	if file == "" {
		file = os.Getenv("SEANCER_OPS_FLEET")
	}
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return f, err
		}
		file = filepath.Join(dir, "seancer", "fleet.toml")
	}
	if err := configutil.Load(file, &f, true); err != nil {
		return f, err
	}
	err := f.validate()
	return f, err
}

func (f *Fleet) validate() error {
	seen := map[string]bool{}
	for i := range f.Nodes {
		n := &f.Nodes[i]
		if n.Service == "" {
			n.Service = "seancerd.service"
		}
		if !alias.MatchString(n.Name) || seen[n.Name] {
			return fmt.Errorf("invalid or duplicate node %q", n.Name)
		}
		seen[n.Name] = true
		if n.Role != "entry" && n.Role != "worker" || n.Scope != "user" && n.Scope != "system" {
			return fmt.Errorf("%s: invalid role or systemd_scope", n.Name)
		}
		if !alias.MatchString(n.SSH) || !alias.MatchString(n.Service) || n.SudoSSH != "" && !alias.MatchString(n.SudoSSH) || n.Label != "" && !alias.MatchString(n.Label) {
			return fmt.Errorf("%s: invalid SSH alias, unit or label", n.Name)
		}
		if n.Bin == "" || n.Config == "" || n.Data == "" {
			return fmt.Errorf("%s: seancerd_bin, config_path and data_root required", n.Name)
		}
		for _, p := range []string{n.Bin, n.Config, n.Env, n.Data, n.Adapter, n.PDKs, n.PDKRoot, n.Spectre, n.LogFile} {
			if p != "" && (!remotePath.MatchString(p) || path.Clean(p) != p) {
				return fmt.Errorf("%s: invalid remote path", n.Name)
			}
		}
	}
	if !seen[f.Meta.Entry] {
		return errors.New("fleet.entry must name a configured node")
	}
	if f.Meta.Name == "" {
		return errors.New("fleet.name required")
	}
	if f.Meta.RollingOrder == nil {
		for _, n := range f.Nodes {
			if n.Name != f.Meta.Entry {
				f.Meta.RollingOrder = append(f.Meta.RollingOrder, n.Name)
			}
		}
		f.Meta.RollingOrder = append(f.Meta.RollingOrder, f.Meta.Entry)
	}
	if len(f.Meta.RollingOrder) != len(seen) {
		return errors.New("rolling_order must include every node exactly once")
	}
	for _, name := range f.Meta.RollingOrder {
		if !seen[name] {
			return errors.New("unknown or repeated node in rolling_order")
		}
		delete(seen, name)
	}
	return nil
}

func (f Fleet) targets(name string, all, rolling bool) ([]Node, error) {
	if name != "" && all {
		return nil, errors.New("choose --node or --all")
	}
	if !all {
		if name == "" {
			name = f.Meta.Entry
		}
		for _, n := range f.Nodes {
			if n.Name == name {
				return []Node{n}, nil
			}
		}
		return nil, errors.New("unknown node")
	}
	if !rolling {
		return f.Nodes, nil
	}
	byName := make(map[string]Node, len(f.Nodes))
	for _, n := range f.Nodes {
		byName[n.Name] = n
	}
	nodes := make([]Node, 0, len(f.Nodes))
	for _, name := range f.Meta.RollingOrder {
		nodes = append(nodes, byName[name])
	}
	return nodes, nil
}
