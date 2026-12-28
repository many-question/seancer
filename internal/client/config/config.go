// Package config loads trusted user credentials separately from project policy.
package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/many-question/seancer/internal/configutil"
	"github.com/many-question/seancer/internal/proto"
)

type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	if string(b) == "0s" {
		*d = 0
		return nil
	}
	n, err := proto.ParseSeconds(string(b))
	if err != nil {
		return err
	}
	if n > math.MaxInt64/int64(time.Second) {
		return errors.New("duration overflow")
	}
	*d = Duration(time.Duration(n) * time.Second)
	return nil
}

func (d Duration) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%ds", d/Duration(time.Second)), nil
}

type Bytes int64

func (n *Bytes) UnmarshalText(b []byte) error {
	v, err := proto.ParseBytes(string(b))
	*n = Bytes(v)
	return err
}

type Client struct {
	DefaultWait Duration `toml:"default_wait" json:"default_wait"`
	AutoFetch   Bytes    `toml:"auto_fetch" json:"auto_fetch"`
	StateDir    string   `toml:"state_dir" json:"state_dir"`
}

type Pack struct {
	ExternalPaths []string `toml:"external_paths" json:"external_paths"`
	AbsolutePaths string   `toml:"absolute_paths" json:"absolute_paths"`
}

type secret string

func (secret) String() string               { return "[redacted]" }
func (secret) GoString() string             { return "[redacted]" }
func (secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

type Server struct {
	CAFile         string `toml:"ca_file" json:"-"`
	ClientCert     string `toml:"client_cert" json:"-"`
	ClientKey      string `toml:"client_key" json:"-"`
	ServerName     string `toml:"server_name" json:"server_name,omitempty"`
	Proxy          string `toml:"proxy" json:"proxy,omitempty"`
	configDir      string
	DiscoverRelays *bool  `toml:"discover_relays" json:"discover_relays,omitempty"`
	RelayVia       string `toml:"-" json:"-"`
	Name           string `json:"name"`
	Disabled       bool   `json:"disabled,omitempty"`
	URL            string `json:"url"`
	KeyEnv         string `toml:"key_env" json:"key_env,omitempty"`
	KeyCmd         secret `toml:"key_cmd" json:"-"`
	Key            secret `json:"-"`
}

func (s Server) Discover() bool {
	return s.RelayVia == "" && (s.DiscoverRelays == nil || *s.DiscoverRelays)
}

// Token runs only commands from the user configuration. Never include command
// text, output or environment values in diagnostics.
func (s Server) Token(ctx context.Context) (string, error) {
	v := string(s.Key)
	if s.KeyEnv != "" {
		v = os.Getenv(s.KeyEnv)
	}
	if s.KeyCmd != "" {
		shell, flags := "sh", []string{"-c"}
		if runtime.GOOS == "windows" {
			shell, flags = "cmd.exe", []string{"/d", "/s", "/c"}
		}
		b, err := exec.CommandContext(ctx, shell, append(flags, string(s.KeyCmd))...).Output()
		if err != nil {
			return "", fmt.Errorf("server %s: key_cmd failed", s.Name)
		}
		v = string(b)
	}
	v = strings.TrimSpace(v)
	if v == "" || strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("server %s: missing or invalid key", s.Name)
	}
	return v, nil
}

type MCP struct {
	AllowPurge  bool     `toml:"allow_purge" json:"allow_purge"`
	ExposeKinds []string `toml:"expose_kinds" json:"expose_kinds"`
	MaxWait     Duration `toml:"max_wait" json:"max_wait"`
}

type Effective struct {
	MCP       MCP               `toml:"mcp" json:"mcp"`
	Client    Client            `json:"client"`
	Servers   []Server          `json:"servers"`
	Pack      Pack              `json:"pack"`
	Routing   Routing           `json:"routing"`
	Retry     Retry             `json:"retry"`
	Policy    Policy            `toml:"-" json:"policy"`
	Params    map[string]any    `toml:"-" json:"params,omitempty"`
	Resources proto.Resources   `toml:"-" json:"resources"`
	Labels    map[string]string `toml:"-" json:"labels,omitempty"`
	Override  Overrides         `toml:"-" json:"override"`
}

type Config struct {
	Effective
	Rules []Rule `json:"rules"`
}

func (e Effective) validate() error {
	r := e.Routing
	if r.Strategy != "cheapest_available" && r.Strategy != "priority" {
		return errors.New("invalid routing.strategy")
	}
	if r.QuoteTimeout <= 0 || r.Affinity.TTL <= 0 || r.StartGrace < 0 {
		return errors.New("invalid routing duration")
	}
	if k := r.Affinity.Key; k != "none" && (!strings.HasPrefix(k, "label:") || len(k) == 6) {
		return errors.New("invalid routing.affinity.key")
	}
	if e.Retry.ConfirmRetries < 0 || e.Retry.MaxAttempts < 1 {
		return errors.New("invalid retry counts")
	}
	if e.Pack.AbsolutePaths != "error" && e.Pack.AbsolutePaths != "copy" {
		return errors.New("invalid pack.absolute_paths")
	}
	return nil
}

func expand(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

func UserConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	file := os.Getenv("SEANCER_CONFIG")
	if file == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		file = filepath.Join(dir, "seancer", "config.toml")
	}
	return filepath.Abs(expand(file, home))
}

func ProjectConfigPath() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(dir, ".seancer.toml")
		_, err := os.Stat(p)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func Load() (Config, error) {
	file, err := UserConfigPath()
	if err != nil {
		return Config{}, err
	}
	return load(file)
}

func load(file string) (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	state := os.Getenv("XDG_STATE_HOME")
	if runtime.GOOS == "windows" {
		state = os.Getenv("LOCALAPPDATA")
		if state == "" {
			state = filepath.Join(home, "AppData", "Local")
		}
	} else if !filepath.IsAbs(state) {
		state = filepath.Join(home, ".local", "state")
	}
	c := Config{Effective: Effective{
		MCP:    MCP{MaxWait: Duration(30 * time.Second), ExposeKinds: []string{}},
		Client: Client{Duration(10 * time.Second), proto.MiB, filepath.Join(state, "seancer")},
		Pack:   Pack{AbsolutePaths: "error"},
		Routing: Routing{Strategy: "cheapest_available", QuoteTimeout: Duration(3 * time.Second), StartGrace: Duration(30 * time.Second), AllowOverride: true,
			Locality: Locality{MaxTransfer: 2 * proto.GiB}, Affinity: Affinity{Key: "label:campaign", TTL: Duration(7 * 24 * time.Hour)}},
		Retry: Retry{2, 2, true},
	}}
	if err := configutil.Load(file, &c, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("%s: invalid or unknown user configuration field: %w", file, err)
	}
	p, err := ProjectConfigPath()
	if err != nil {
		return Config{}, err
	}
	if p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return Config{}, err
		}
		var project struct {
			MCP     MCP `toml:"mcp"`
			Pack    Pack
			Routing Routing
			Retry   Retry
			Rules   []Rule
		}
		project.MCP = c.MCP
		project.Pack, project.Routing, project.Retry = c.Pack, c.Routing, c.Retry
		if err := configutil.Decode(bytes.NewReader(b), &project, true); err != nil {
			return Config{}, fmt.Errorf("%s: invalid project config ([client] and [[servers]] forbidden): %w", p, err)
		}
		c.MCP = project.MCP
		c.Pack, c.Routing, c.Retry = project.Pack, project.Routing, project.Retry
		c.Rules = append(c.Rules, project.Rules...)
	}
	if c.MCP.MaxWait <= 0 {
		return Config{}, errors.New("mcp.max_wait must be positive")
	}
	if c.Client.StateDir == "" {
		return Config{}, errors.New("empty client.state_dir")
	}
	c.Client.StateDir = expand(c.Client.StateDir, home)
	for i, p := range c.Pack.ExternalPaths {
		c.Pack.ExternalPaths[i] = expand(p, home)
	}
	for i := range c.Servers {
		c.Servers[i].configDir = filepath.Dir(file)
	}
	if err := validateServers(c.Servers); err != nil {
		return Config{}, err
	}
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	for i, r := range c.Rules {
		if err := r.validate(c.Effective); err != nil {
			return Config{}, fmt.Errorf("rules[%d]: %w", i, err)
		}
	}
	return c, nil
}

func validateServers(servers []Server) error {
	seen := map[string]bool{}
	for i := range servers {
		s := &servers[i]
		if len([]rune(s.Name)) < 2 || strings.ContainsAny(s.Name, ":/") || strings.IndexFunc(s.Name, unicode.IsSpace) >= 0 || seen[s.Name] {
			return fmt.Errorf("invalid or duplicate server name %q", s.Name)
		}
		seen[s.Name] = true
		u, err := url.Parse(s.URL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || strings.ContainsAny(s.URL, "?#") {
			return fmt.Errorf("server %s: invalid URL", s.Name)
		}
		s.URL = strings.TrimRight(u.String(), "/")
		if err = s.validateTLS(u); err != nil {
			return fmt.Errorf("server %s: %w", s.Name, err)
		}
		if s.Key != "" && (s.KeyEnv != "" || s.KeyCmd != "") || s.KeyCmd != "" && s.KeyEnv != "" {
			return fmt.Errorf("server %s: conflicting credential sources", s.Name)
		}
	}
	return nil
}
