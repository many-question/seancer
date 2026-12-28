package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type ServerUpdate struct {
	// Arbitrary paths are accepted only from the CLI, never the UI decoder.
	CAFile         string `toml:"ca_file,omitempty" json:"-"`
	ClientCert     string `toml:"client_cert,omitempty" json:"-"`
	ClientKey      string `toml:"client_key,omitempty" json:"-"`
	ServerName     string `toml:"server_name,omitempty" json:"server_name"`
	Proxy          string `toml:"proxy,omitempty" json:"proxy"`
	CredentialDir  string `toml:"-" json:"credential_dir"`
	TLSMode        string `toml:"-" json:"tls_mode"`
	SystemCA       bool   `toml:"-" json:"system_ca"`
	KeepTLS        bool   `toml:"-" json:"keep_tls"`
	ClearTLS       bool   `toml:"-" json:"clear_tls"`
	SetServerName  bool   `toml:"-" json:"set_server_name"`
	ResetProxy     bool   `toml:"-" json:"reset_proxy"`
	CLI            bool   `toml:"-" json:"-"`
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
	name := u.Original
	if name == "" {
		name = s.Name
	}
	var prev Server
	for _, v := range old {
		if v.Name == name {
			prev = v
			break
		}
	}
	if prev.Name == "" && (u.KeepSecret || u.KeepTLS) {
		return Server{}, errors.New("unknown original server")
	}
	if s.DiscoverRelays == nil {
		s.DiscoverRelays = prev.DiscoverRelays
	}
	keep := u.KeepSecret && s.AuthType() == "none"
	if keep {
		s.Key, s.KeyCmd, s.KeyEnv = prev.Key, prev.KeyCmd, prev.KeyEnv
	}
	if err := u.tlsUpdate(&s, prev); err != nil {
		return Server{}, err
	}
	list := []Server{s}
	if err := validateServers(list); err != nil {
		return Server{}, err
	}
	s = list[0]
	if prev.Name != "" {
		if prev.hasTLS() && strings.HasPrefix(s.URL, "http://") {
			return Server{}, ErrTargetChanged
		}
		reuseSecret := keep && prev.AuthType() != "none"
		reuseCertificate := s.ClientCert != "" && u.ClientCert == "" && u.CredentialDir == ""
		if u.changedTarget(prev, s) && (reuseSecret || reuseCertificate) {
			return Server{}, ErrTargetChanged
		}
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
		u.CAFile, u.ClientCert, u.ClientKey = s.CAFile, s.ClientCert, s.ClientKey
		u.ServerName, u.Proxy = s.ServerName, s.Proxy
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
	dir := v.CredentialDir()
	return map[string]any{
		"name": v.Name, "url": v.URL, "disabled": v.Disabled, "discover_relays": v.Discover(),
		"auth_type": v.AuthType(), "key_env": v.KeyEnv, "has_secret": v.Key != "" || v.KeyCmd != "",
		"tls_mode": v.TLSMode(), "server_name": v.ServerName, "proxy": v.Proxy, "effective_proxy": v.ProxyMode(),
		"has_ca": v.CAFile != "", "has_client_cert": v.ClientCert != "", "credential_dir": dir,
		"tls_custom_paths": dir == "" && (v.CAFile != "" || v.ClientCert != ""),
	}
}
