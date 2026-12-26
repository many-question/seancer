package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type ServerUpdate struct {
	DiscoverRelays *bool  `toml:"discover_relays,omitempty" json:"discover_relays,omitempty"`
	Name           string `json:"name" toml:"name"`
	URL            string `json:"url" toml:"url"`
	Disabled       bool   `json:"disabled" toml:"disabled,omitempty"`
	KeyEnv         string `json:"key_env" toml:"key_env,omitempty"`
	KeyCmd         string `json:"key_cmd" toml:"key_cmd,omitempty"`
	Key            string `json:"key" toml:"key,omitempty"`
	KeepSecret     bool   `json:"keep_secret" toml:"-"`
	Original       string `json:"original" toml:"-"`
}

func (s Server) AuthType() string {
	switch {
	case s.KeyEnv != "":
		return "key_env"
	case s.KeyCmd != "":
		return "key_cmd"
	case s.Key != "":
		return "key"
	}
	return "none"
}

func (u ServerUpdate) Resolve(old []Server) (Server, error) {
	s := Server{DiscoverRelays: u.DiscoverRelays, Name: u.Name, URL: u.URL, Disabled: u.Disabled, KeyEnv: u.KeyEnv, KeyCmd: secret(u.KeyCmd), Key: secret(u.Key)}
	list := []Server{s}
	if err := validateServers(list); err != nil {
		return Server{}, err
	}
	s = list[0]
	keep := u.KeepSecret && s.AuthType() == "none"
	name := u.Original
	if name == "" {
		name = s.Name
	}
	for _, v := range old {
		if v.Name != name {
			continue
		}
		if s.DiscoverRelays == nil {
			s.DiscoverRelays = v.DiscoverRelays
		}
		if keep {
			s.Key, s.KeyCmd, s.KeyEnv = v.Key, v.KeyCmd, v.KeyEnv
		}
		return s, nil
	}
	if keep {
		return Server{}, errors.New("unknown original server")
	}
	return s, nil
}

// SaveUserServers validates the complete candidate before replacing the user file.
func SaveUserServers(file string, updates []ServerUpdate) error {
	if strings.EqualFold(filepath.Base(file), ".seancer.toml") {
		return errors.New("project config is read-only")
	}
	obj := map[string]any{}
	b, err := os.ReadFile(file)
	if err == nil {
		if err = toml.Unmarshal(b, &obj); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	old, err := load(file)
	if err != nil {
		return err
	}
	rows := make([]ServerUpdate, 0, len(updates))
	for _, u := range updates {
		s, e := u.Resolve(old.Servers)
		if e != nil {
			return e
		}
		u.DiscoverRelays = s.DiscoverRelays
		u.Key, u.KeyCmd, u.KeyEnv = string(s.Key), string(s.KeyCmd), s.KeyEnv
		rows = append(rows, u)
	}
	obj["servers"] = rows
	b, err = toml.Marshal(obj)
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".seancer-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if _, err = load(f.Name()); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}

// Redacted reports the credential source without exposing keys or commands.
func (v Server) Redacted() map[string]any {
	return map[string]any{"discover_relays": v.Discover(), "name": v.Name, "url": v.URL, "disabled": v.Disabled, "auth_type": v.AuthType(), "key_env": v.KeyEnv, "has_secret": v.Key != "" || v.KeyCmd != ""}
}
