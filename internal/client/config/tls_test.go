package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTLSConfig(t *testing.T) {
	dir := setup(t)
	file, _ := UserConfigPath()
	const server = "[[servers]]\nname='aa'\nurl='https://example.org'\n"
	for _, bad := range []string{"client_cert='x'", "client_key='x'", "proxy='anything'", "insecure_skip_verify=true", "server_name='1.2.3.4'", "server_name='::1'", "server_name='a..b'", "server_name='a/b'", "server_name='bad name'", "server_name='bad:8888'", "server_name='-bad'", "server_name='中文'"} {
		write(t, file, server+bad)
		if _, err := Load(); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	for _, bad := range []string{"ca_file='x'", "server_name='a.test'", "client_cert='a'\nclient_key='b'"} {
		write(t, file, strings.Replace(server, "https:", "http:", 1)+bad)
		if _, err := Load(); err == nil {
			t.Fatal("HTTP accepted", bad)
		}
	}
	write(t, file, server+`key='sensitive'
ca_file='outside/authority.crt'
client_cert='~/custom.crt'
client_key='~\private.key'
server_name='  entry.example.org  '
disabled=true
`)
	child := filepath.Join(dir, "project")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(child)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	s := cfg.Servers[0]
	if s.CredentialPath(s.CAFile) != filepath.Join(dir, "outside", "authority.crt") || s.CredentialPath(s.ClientCert) != filepath.Join(home, "custom.crt") || s.CredentialPath(s.ClientKey) != filepath.Join(home, "private.key") || s.ServerName != "entry.example.org" || s.ProxyMode() != "direct" {
		t.Fatal("path resolution")
	}
	b, _ := json.Marshal(cfg)
	for _, v := range []string{"sensitive", "authority.crt", "custom.crt", "private.key"} {
		if strings.Contains(string(b), v) {
			t.Fatal("leaked", v)
		}
	}
	if s.Redacted()["tls_custom_paths"] != true || s.Redacted()["tls_mode"] != "mtls" {
		t.Fatal(s.Redacted())
	}
	u := ServerUpdate{Name: s.Name, URL: s.URL, KeepSecret: true}
	if err = SaveUserServers(file, []ServerUpdate{u}); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil || cfg.Servers[0].CAFile != s.CAFile || cfg.Servers[0].ClientKey != s.ClientKey || cfg.Servers[0].Key != s.Key {
		t.Fatal("TLS lost", err)
	}
	for _, v := range []ServerUpdate{
		{URL: "https://other", KeepSecret: true}, {URL: "https://example.org:99", Key: "new"}, {URL: s.URL, CAFile: "other", KeepSecret: true}, {URL: s.URL, ServerName: "other", Key: "new"}, {URL: "http://example.org", ClearTLS: true, Key: "new"}, {URL: s.URL, KeepSecret: true, ClearTLS: true},
	} {
		v.Name = s.Name
		if _, e := v.Resolve(cfg.Servers); e == nil {
			t.Fatal("accepted changed target")
		}
	}
	u.KeepSecret = false
	u.Key = "new"
	u.ClearTLS = true
	if err = SaveUserServers(file, []ServerUpdate{u}); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load()
	if err != nil || cfg.Servers[0].hasTLS() || cfg.Servers[0].ProxyMode() != "env" {
		t.Fatal("clear failed", err)
	}
	write(t, ".seancer.toml", server+"ca_file='test'")
	if _, err = Load(); err == nil {
		t.Fatal("project TLS accepted")
	}
}

func TestCredentialRoot(t *testing.T) {
	dir := setup(t)
	file, _ := UserConfigPath()
	if len(Credentials(file)) != 0 {
		t.Fatal("missing")
	}
	parent := filepath.Join(dir, "credentials")
	if err := os.MkdirAll(filepath.Join(parent, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	if len(Credentials(file)) != 0 {
		t.Fatal("empty")
	}
	for _, p := range []string{"", ".", "..", "../other", `..\other`, "sub/name", "/absolute", "C:other"} {
		if ValidCredentialDir(p) {
			t.Fatal(p)
		}
	}
	outside := filepath.Join(dir, "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(outside, "ca.crt"), "dummy")
	if err := os.Symlink(outside, filepath.Join(parent, "escape")); err != nil {
		t.Skip("no symlink privilege")
	}
	if len(Credentials(file)) != 0 {
		t.Fatal("link followed")
	}
	s := Server{CAFile: "credentials/escape/ca.crt"}
	if _, err := s.ReadPEM(s.CAFile); err == nil {
		t.Fatal("escaped")
	}
}

func TestTLSBasePathChange(t *testing.T) {
	s := Server{Name: "gw", URL: "https://gw/team-a", Key: "saved", ClientCert: "cert", ClientKey: "key"}
	for _, url := range []string{"https://gw/team-b", "https://gw/team%2Da"} {
		for _, u := range []ServerUpdate{{Name: s.Name, URL: url, KeepSecret: true, ClearTLS: true}, {Name: s.Name, URL: url, Key: "new"}} {
			if _, err := u.Resolve([]Server{s}); err != ErrTargetChanged {
				t.Fatal(url, err)
			}
		}
	}
	if _, err := (ServerUpdate{Name: s.Name, URL: s.URL + "/", KeepSecret: true}).Resolve([]Server{s}); err != nil {
		t.Fatal(err)
	}
}
