package router

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
)

// A pool belongs to one immutable config snapshot. Only physical entries
// own transports. A claim's lease guard is always applied after lookup.
type TransportPool struct {
	entries sync.Map // explicit alias -> *http.Transport
}

func (p *TransportPool) CloseIdleConnections() {
	p.entries.Range(func(_, v any) bool { v.(*http.Transport).CloseIdleConnections(); return true })
}

func (p *TransportPool) transport(s config.Server) (*http.Transport, error) {
	name := s.Name
	if s.RelayVia != "" {
		name = s.RelayVia
	}
	if t, ok := p.entries.Load(name); ok {
		return t.(*http.Transport), nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.Proxy = http.ProxyFromEnvironment
	if s.ProxyMode() == "direct" {
		tr.Proxy = nil
	} else if s.CAFile != "" || s.ClientCert != "" || s.ServerName != "" {
		// HTTPS proxies would also receive the origin TLS configuration.
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			proxy, err := http.ProxyFromEnvironment(req)
			if proxy != nil && strings.EqualFold(proxy.Scheme, "https") {
				return nil, errors.New("HTTPS proxy cannot be used with custom TLS settings; use direct or an HTTP CONNECT proxy")
			}
			return proxy, err
		}
	}
	tc := &tls.Config{ServerName: s.ServerName}
	if s.CAFile != "" {
		data, err := s.ReadPEM(s.CAFile)
		if err != nil {
			return nil, api.InvalidCA
		}
		tc.RootCAs = x509.NewCertPool()
		if !tc.RootCAs.AppendCertsFromPEM(data) {
			return nil, api.InvalidCA
		}
	}
	if s.ClientCert != "" {
		cert, err := s.ReadPEM(s.ClientCert)
		if err != nil {
			return nil, api.InvalidClient
		}
		key, err := s.ReadPEM(s.ClientKey)
		if err != nil {
			return nil, api.InvalidClient
		}
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			return nil, api.InvalidClient
		}
		for _, der := range pair.Certificate {
			c, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, api.InvalidClient
			}
			if now := time.Now(); now.Before(c.NotBefore) || now.After(c.NotAfter) {
				return nil, api.Expired
			}
		}
		tc.MinVersion = tls.VersionTLS13
		tc.Certificates = []tls.Certificate{pair}
	}
	tr.TLSClientConfig = tc
	t, _ := p.entries.LoadOrStore(name, tr)
	return t.(*http.Transport), nil
}

func (r *Router) ClientFor(ctx context.Context, s config.Server) (*api.Client, error) {
	token, err := s.Token(ctx)
	if err != nil {
		return nil, fail(2, "invalid_credentials", err)
	}
	tr := r.Transport
	if tr == nil {
		pool := r.Pool
		if pool == nil {
			pool = new(TransportPool)
		}
		base, err := pool.transport(s)
		if err != nil {
			return nil, err
		}
		tr = base
	}
	if r.checkLease != nil {
		tr = guarded{tr, r.checkLease}
	}
	return api.NewWithServerName(s.URL, token, tr, s.ServerName), nil
}
