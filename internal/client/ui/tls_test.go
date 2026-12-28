package ui

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/proto"
)

func TestTLSSettings(t *testing.T) {
	s := setup(t)
	h := s.handler("http://local", "session")
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.TLS.Version != tls.VersionTLS13 || len(r.TLS.PeerCertificates) == 0 || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("wrong credentials")
		}
		send(w, proto.Info{InstanceID: "remote", User: "alice"})
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()
	file, _ := config.UserConfigPath()
	dir := filepath.Join(filepath.Dir(file), "credentials", "team")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	put := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	put("ca.crt", cert)
	put("client.crt", cert)
	put("client.key", []byte("sensitive-invalid"))
	call := func(method string, body any, status int) string {
		t.Helper()
		path := "/api/config/servers"
		if method == "POST" {
			path += "/test"
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("X-Seancer-Key", "session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		out := w.Body.String()
		if w.Code != status || strings.Contains(out, "sensitive") || strings.Contains(out, "test-token") || strings.Contains(out, "client.key") || strings.Contains(out, "PRIVATE KEY") {
			t.Fatalf("%d %s", w.Code, out)
		}
		return out
	}
	meta := call("GET", nil, 200)
	if !strings.Contains(meta, `"has_client_cert":true`) || !strings.Contains(meta, "not_after") {
		t.Fatal(meta)
	}
	for _, v := range []object{
		{"client_key": "arbitrary"}, {"ca_file": "arbitrary"}, {"client_cert": "arbitrary"}, {"tls_mode": "mtls", "credential_dir": "../other"}, {"tls_mode": "ca", "credential_dir": dir},
	} {
		v["name"], v["url"], v["key"] = "aa", srv.URL, "test-token"
		call("POST", v, 400)
		call("PUT", object{"servers": []object{v}}, 400)
	}
	row := object{"name": "aa", "url": srv.URL, "key": "test-token", "tls_mode": "mtls", "credential_dir": "team"}
	if b := call("POST", row, 200); !strings.Contains(b, "tls_client_invalid") {
		t.Fatal(b)
	}
	key, e := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
	if e != nil {
		t.Fatal(e)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	put("client.key", keyPEM)
	if b := call("POST", row, 200); !strings.Contains(b, `"tls_verified":true`) || !strings.Contains(b, "server_not_after") {
		t.Fatal(b)
	}
	if _, e = os.Stat(file); !os.IsNotExist(e) {
		t.Fatal("test wrote config")
	}
	if changed, e := s.State.InstanceChanged(t.Context(), "aa", srv.URL, "other"); changed || e != nil {
		t.Fatal(changed, e)
	}
	old := s.pool
	b := call("PUT", object{"servers": []object{row}}, 200)
	if !strings.Contains(b, `"credential_dir":"team"`) || s.pool == old {
		t.Fatal(b)
	}
	v := s.view()
	_, _, e = v.connect(t.Context(), v.servers[0], "")
	if e != nil {
		t.Fatal(e)
	}
	saved, _ := os.ReadFile(file)
	before := hits.Load()
	for _, r := range []object{
		{"url": "https://example.org", "keep_secret": true}, {"url": "https://example.org", "key": "new", "keep_tls": true}, {"url": srv.URL, "keep_secret": true, "server_name": "changed.example.org"}, {"url": srv.URL, "keep_secret": true, "clear_tls": true}, {"url": "http://example.org", "key": "new", "clear_tls": true},
	} {
		r["name"] = "aa"
		call("POST", r, 400)
		call("PUT", object{"servers": []object{r}}, 400)
	}
	if raw, _ := os.ReadFile(file); !bytes.Equal(raw, saved) || before != hits.Load() {
		t.Fatal("unsafe update")
	}
	put("client.key", []byte("bad"))
	if b := call("POST", object{"name": "aa"}, 200); !strings.Contains(b, "tls_client_invalid") {
		t.Fatal(b)
	}
	if _, _, e = v.connect(t.Context(), v.servers[0], ""); e != nil {
		t.Fatal("test changed live pool", e)
	}
}
