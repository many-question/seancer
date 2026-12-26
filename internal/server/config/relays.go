package config

import (
	"errors"
	"net/url"
	"os"
	"strings"

	"github.com/many-question/seancer/internal/proto"
)

type secret string

func (secret) String() string               { return "[redacted]" }
func (secret) GoString() string             { return "[redacted]" }
func (secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

type Relay struct {
	Name, URL     string
	Disabled      bool
	GatewayKey    secret `toml:"gateway_key" json:"-"`
	GatewayKeyEnv string `toml:"gateway_key_env"`
}
type Gateway struct {
	Enabled        bool
	Key            secret `json:"-"`
	KeyEnv         string `toml:"key_env"`
	AutoCreateUser *bool  `toml:"auto_create_user"`
}

func resolveKey(key *secret, env string, enabled bool) error {
	if *key != "" && env != "" {
		return errors.New("conflicting gateway key sources")
	}
	if !enabled {
		return nil
	}
	if env != "" {
		*key = secret(os.Getenv(env))
	}
	if *key == "" || strings.TrimSpace(string(*key)) != string(*key) || strings.ContainsAny(string(*key), "\r\n\x00") {
		return errors.New("missing or invalid gateway key")
	}
	return nil
}

func (c *Config) validateRelays() error {
	seen := map[string]bool{}
	for i := range c.Relays {
		r := &c.Relays[i]
		if !proto.ValidRelayName(r.Name) || seen[r.Name] {
			return errors.New("invalid or duplicate relay name")
		}
		seen[r.Name] = true
		u, err := url.Parse(r.URL)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(r.URL, "?#") {
			return errors.New("invalid relay URL")
		}
		r.URL = strings.TrimRight(r.URL, "/")
		if err = resolveKey(&r.GatewayKey, r.GatewayKeyEnv, !r.Disabled); err != nil {
			return err
		}
	}
	return resolveKey(&c.Gateway.Key, c.Gateway.KeyEnv, c.Gateway.Enabled)
}
