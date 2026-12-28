package config

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

var ErrTargetChanged = errors.New("target changed: explicitly supply credentials for the new target")

func (s Server) ProxyMode() string {
	if s.Proxy != "" {
		return s.Proxy
	}
	if s.ClientCert != "" {
		return "direct"
	}
	return "env"
}
func (s Server) hasTLS() bool {
	return s.CAFile != "" || s.ClientCert != "" || s.ClientKey != "" || s.ServerName != ""
}
func (s Server) TLSMode() string {
	switch {
	case s.ClientCert != "":
		return "mtls"
	case s.CAFile != "":
		return "ca"
	case strings.HasPrefix(s.URL, "https://"):
		return "https"
	default:
		return "none"
	}
}
func (s *Server) validateTLS(u *url.URL) error {
	if s.ServerName != "" && strings.TrimSpace(s.ServerName) == "" {
		return errors.New("invalid server_name")
	}
	s.ServerName = strings.TrimSpace(s.ServerName)
	if u.Scheme != "https" && s.hasTLS() {
		return errors.New("TLS options require HTTPS")
	}
	if (s.ClientCert == "") != (s.ClientKey == "") {
		return errors.New("client_cert and client_key must be paired")
	}
	if s.Proxy != "" && s.Proxy != "env" && s.Proxy != "direct" {
		return errors.New("invalid proxy")
	}
	if n := s.ServerName; n != "" {
		bad := errors.New("invalid server_name")
		if len(n) > 253 || net.ParseIP(n) != nil {
			return bad
		}
		for _, label := range strings.Split(n, ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return bad
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
					return bad
				}
			}
		}
	}
	return nil
}

// Keep TOML spelling on the server. Resolve only when the entry is used.
func (s Server) CredentialPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		p = expand(p, home)
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	dir := s.configDir
	if dir == "" {
		file, err := UserConfigPath()
		if err != nil {
			return ""
		}
		dir = filepath.Dir(file)
	}
	return filepath.Join(dir, p)
}

func ValidCredentialDir(name string) bool {
	return filepath.IsLocal(name) && name != "." && !strings.ContainsAny(name, "/\\:\x00\r\n")
}
func (s Server) CredentialDir() string {
	path := s.ClientCert
	if path == "" {
		path = s.CAFile
	}
	dir := filepath.Base(filepath.Dir(path))
	if !ValidCredentialDir(dir) {
		return ""
	}
	for file, p := range map[string]string{"ca.crt": s.CAFile, "client.crt": s.ClientCert, "client.key": s.ClientKey} {
		if p != "" && filepath.ToSlash(p) != "credentials/"+dir+"/"+file {
			return ""
		}
	}
	return dir
}

func (u ServerUpdate) tlsUpdate(s *Server, old Server) error {
	s.configDir = old.configDir
	s.Proxy = u.Proxy
	if s.Proxy == "" && !u.ResetProxy {
		s.Proxy = old.Proxy
	}
	files := u.CAFile != "" || u.ClientCert != "" || u.ClientKey != ""
	if u.ClearTLS {
		if u.KeepTLS || files || u.CredentialDir != "" || u.TLSMode != "" || u.ServerName != "" {
			return errors.New("conflicting TLS options")
		}
		return nil
	}
	if u.KeepTLS && (files || u.TLSMode != "" || u.CredentialDir != "") {
		return errors.New("conflicting TLS options")
	}
	s.ServerName = u.ServerName
	if !u.SetServerName && s.ServerName == "" {
		s.ServerName = old.ServerName
	}
	switch u.TLSMode {
	case "":
		if u.CredentialDir != "" {
			return errors.New("missing TLS mode")
		}
		s.CAFile = u.CAFile
		if s.CAFile == "" {
			s.CAFile = old.CAFile
		}
		s.ClientCert, s.ClientKey = u.ClientCert, u.ClientKey
		if s.ClientCert == "" && s.ClientKey == "" {
			s.ClientCert, s.ClientKey = old.ClientCert, old.ClientKey
		}
	case "none", "https":
		if u.CredentialDir != "" {
			return errors.New("unexpected credential directory")
		}
	case "ca", "mtls":
		if !ValidCredentialDir(u.CredentialDir) {
			return errors.New("invalid credential directory")
		}
		dir := "credentials/" + u.CredentialDir + "/"
		s.CAFile = dir + "ca.crt"
		if u.TLSMode == "mtls" {
			s.ClientCert, s.ClientKey = dir+"client.crt", dir+"client.key"
			if u.SystemCA {
				s.CAFile = ""
			}
		}
	default:
		return errors.New("invalid TLS mode")
	}
	return nil
}

func (u ServerUpdate) changedTarget(old, next Server) bool {
	a, _ := url.Parse(old.URL)
	b, _ := url.Parse(next.URL)
	// Retain the CLI's same-host, plain HTTP to HTTPS upgrade.
	upgrade := u.CLI && a.Scheme == "http" && b.Scheme == "https"
	return a.Scheme != b.Scheme && !upgrade || !strings.EqualFold(a.Host, b.Host) || a.EscapedPath() != b.EscapedPath() || old.CAFile != next.CAFile || !strings.EqualFold(old.ServerName, next.ServerName)
}

// This also protects config show --effective, including embedded server lists.
func (s Server) MarshalJSON() ([]byte, error) { return json.Marshal(s.Redacted()) }
