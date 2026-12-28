package router

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

type testID struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func issue(t *testing.T, parent *testID, name string, usage x509.ExtKeyUsage, expired bool) testID {
	t.Helper()
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	v := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	if expired {
		v.NotAfter = now.Add(-time.Hour)
	}
	if parent == nil {
		v.IsCA = true
		v.KeyUsage |= x509.KeyUsageCertSign
		parent = &testID{v, key}
	} else {
		v.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		if usage == x509.ExtKeyUsageServerAuth {
			v.DNSNames = []string{name}
			v.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		}
	}
	raw, e := x509.CreateCertificate(rand.Reader, v, parent.cert, &key.PublicKey, parent.key)
	if e != nil {
		t.Fatal(e)
	}
	cert, e := x509.ParseCertificate(raw)
	if e != nil {
		t.Fatal(e)
	}
	return testID{cert, key}
}

func tlsNode(t *testing.T, name string, expired bool) (config.Server, *atomic.Int32) {
	t.Helper()
	ca := issue(t, nil, "root-"+name, 0, false)
	server := issue(t, &ca, name+".example.org", x509.ExtKeyUsageServerAuth, expired)
	client := issue(t, &ca, "client-"+name, x509.ExtKeyUsageClientAuth, false)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	hits := new(atomic.Int32)
	h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !strings.HasPrefix(r.Host, name+".example.org:") || r.TLS.Version != tls.VersionTLS13 || r.TLS.ServerName != name+".example.org" || r.TLS.PeerCertificates[0].Subject.CommonName != "client-"+name {
			t.Error("wrong TLS identity")
		}
		id := name
		if r.URL.Path == "/v1/relays/worker/v1/info" {
			id = "worker"
		} else if r.URL.Path != "/v1/info" {
			t.Error(r.URL.Path)
		}
		json.NewEncoder(w).Encode(proto.Info{InstanceID: id, User: "alice", Features: []string{"relays"}, Relays: []proto.RelayInfo{{Name: "worker"}}})
	}))
	h.Config.ErrorLog = log.New(io.Discard, "", 0)
	h.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, Certificates: []tls.Certificate{{Certificate: [][]byte{server.cert.Raw}, PrivateKey: server.key}}}
	h.StartTLS()
	t.Cleanup(h.Close)
	dir := t.TempDir()
	put := func(file, typ string, raw []byte) string {
		p := filepath.Join(dir, file)
		if e := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: raw}), 0600); e != nil {
			t.Fatal(e)
		}
		return p
	}
	raw, e := x509.MarshalPKCS8PrivateKey(client.key)
	if e != nil {
		t.Fatal(e)
	}
	return config.Server{Name: name, URL: h.URL, Key: "test-key", ServerName: name + ".example.org", CAFile: put("ca.crt", "CERTIFICATE", ca.cert.Raw), ClientCert: put("client.crt", "CERTIFICATE", client.cert.Raw), ClientKey: put("client.key", "PRIVATE KEY", raw)}, hits
}

func TestTLSIsolationAndLease(t *testing.T) {
	ctx := t.Context()
	a, hits := tlsNode(t, "aa", false)
	b, _ := tlsNode(t, "bb", false)
	r, _, _ := fixture(t)
	r.Config.Servers = []config.Server{a, b}
	r.Pool = new(TransportPool)
	defer r.Pool.CloseIdleConnections()
	for _, s := range []config.Server{a, b, a} {
		c, err := r.ClientFor(ctx, s)
		check(t, err, 0, "")
		info, err := c.Info(ctx)
		check(t, err, 0, "")
		if info.InstanceID != s.Name {
			t.Fatal(info)
		}
		if s.Name == "aa" {
			check(t, r.Bind(ctx, s, info, false), 0, "")
		}
	}
	ta, _ := r.Pool.transport(a)
	tb, _ := r.Pool.transport(b)
	if ta == tb || ta.TLSClientConfig.RootCAs == tb.TLSClientConfig.RootCAs || ta.MaxIdleConnsPerHost != 8 || ta.Proxy != nil || ta.TLSClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatal("transport isolation")
	}
	// Reopen the cached alias without probing the gateway.
	relay, ok := r.Lookup(ctx, r.Config.Servers, "worker")
	if !ok || relay.RelayVia != "aa" {
		t.Fatal(relay)
	}
	via, _ := r.Pool.transport(relay)
	if via != ta {
		t.Fatal("pool not shared")
	}
	_, info, e := r.identify(ctx, "worker")
	check(t, e, 0, "")
	if info.InstanceID != "worker" {
		t.Fatal(info)
	}
	a1, e := r.acquire(ctx, "tls-lease", false, time.Now().Add(time.Minute))
	check(t, e, 0, "")
	c, e := a1.ClientFor(ctx, relay)
	check(t, e, 0, "")
	_, e = c.Info(ctx)
	check(t, e, 0, "")
	a1.release()
	before := hits.Load()
	if _, e = c.Info(ctx); !errors.Is(e, state.ErrLeaseLost) || hits.Load() != before {
		t.Fatal("expired lease passed", e)
	}
	other, e := r.ClientFor(ctx, a)
	check(t, e, 0, "")
	_, e = other.Info(ctx)
	check(t, e, 0, "")
	if hits.Load() != before+1 {
		t.Fatal("claim guard leaked into pool")
	}
}

func TestTLSErrors(t *testing.T) {
	a, _ := tlsNode(t, "good", false)
	other, _ := tlsNode(t, "other", false)
	expired, _ := tlsNode(t, "expired", true)
	huge := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(huge, make([]byte, (1<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want api.TLSError
		edit func(*config.Server)
	}{
		{"missing certificate", api.HandshakeFailed, func(s *config.Server) { s.ClientCert = ""; s.ClientKey = "" }},
		{"wrong CA", api.Untrusted, func(s *config.Server) { s.CAFile = other.CAFile }},
		{"wrong SNI", api.Untrusted, func(s *config.Server) { s.ServerName = "unknown.example.org" }},
		{"expired", api.Expired, func(s *config.Server) { *s = expired }},
		{"wrong key", api.InvalidClient, func(s *config.Server) { s.ClientKey = other.ClientKey }},
		{"large file", api.InvalidClient, func(s *config.Server) { s.ClientKey = huge }},
		{"directory", api.InvalidCA, func(s *config.Server) { s.CAFile = filepath.Dir(huge) }},
		{"missing CA", api.InvalidCA, func(s *config.Server) { s.CAFile = huge + "-missing" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := a
			tc.edit(&s)
			r := Router{Pool: new(TransportPool)}
			defer r.Pool.CloseIdleConnections()
			c, e := r.ClientFor(t.Context(), s)
			if e == nil {
				_, e = c.Info(t.Context())
			}
			if api.TLSCode(e) != string(tc.want) || e.Error() != string(tc.want) {
				t.Fatalf("want %s got %v", tc.want, e)
			}
		})
	}
}

func TestTLSProxy(t *testing.T) {
	scheme := os.Getenv("SEANCER_PROXY_TEST")
	if scheme == "" {
		for _, scheme := range []string{"http", "https"} {
			t.Setenv("SEANCER_PROXY_TEST", scheme)
			t.Setenv("HTTPS_PROXY", scheme+"://proxy.example.org:8080")
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			cmd := exec.Command(os.Args[0], "-test.run=^TestTLSProxy$")
			if out, e := cmd.CombinedOutput(); e != nil {
				t.Fatal(e, string(out))
			}
		}
		return
	}
	s, _ := tlsNode(t, "aa", false)
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "https://service.example.org", nil)
	for _, mode := range []string{"", "direct", "env"} {
		s.Proxy = mode
		p := new(TransportPool)
		tr, e := p.transport(s)
		check(t, e, 0, "")
		if mode == "env" {
			proxy, e := tr.Proxy(req)
			if scheme == "https" {
				if proxy != nil || e == nil || !strings.Contains(e.Error(), "HTTPS proxy") {
					t.Fatal("HTTPS proxy accepted", proxy, e)
				}
				continue
			}
			if e != nil || proxy == nil || !strings.HasPrefix(proxy.Host, "proxy.example.org:") {
				t.Fatal(proxy, e)
			}
		} else if tr.Proxy != nil {
			t.Fatal("unexpected proxy")
		}
	}
	legacy, e := new(TransportPool).transport(config.Server{Name: "bb", URL: "https://service.example.org"})
	check(t, e, 0, "")
	if legacy.Proxy == nil || legacy.TLSClientConfig.MinVersion != 0 {
		t.Fatal("legacy behavior changed")
	}
}
