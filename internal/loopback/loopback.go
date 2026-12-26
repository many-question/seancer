// Package loopback serves authenticated local web applications.
package loopback

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

var loopbackHosts = []string{"127.0.0.1", "::1", "localhost"}

func Serve(ctx context.Context, handler func(string, string, ...string) http.Handler, addr string, panel, machine bool, in io.Reader, out io.Writer, allowed ...string) error {
	for _, origin := range allowed {
		switch origin {
		case "http://tauri.localhost", "https://tauri.localhost", "tauri://localhost":
		default:
			return errors.New("ui --allow-origin requires a local Tauri origin")
		}
	}
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !slices.Contains(loopbackHosts, host) {
		return errors.New("ui requires a loopback address")
	}
	if host == "localhost" {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	var raw [32]byte
	rand.Read(raw[:])
	key := hex.EncodeToString(raw[:])
	origin := "http://" + ln.Addr().String()
	url := origin + "/"
	if panel {
		url += "?shell=panel"
	}
	url += "#key=" + key
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	srv := &http.Server{Handler: handler(origin, key, allowed...), BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 5 * time.Second}
	if machine {
		err = json.NewEncoder(out).Encode(map[string]any{"url": url, "origin": origin, "key": key, "panel": panel})
	} else {
		_, err = fmt.Fprintln(out, url)
	}
	if err != nil {
		return err
	}
	if f, ok := out.(interface{ Flush() error }); ok {
		if err = f.Flush(); err != nil {
			return err
		}
	}
	if in != nil {
		go func() { io.Copy(io.Discard, in); stop() }()
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(deadline) != nil {
			srv.Close()
		}
		close(done)
	}()
	err = srv.Serve(ln)
	stop()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func Protect(files fs.FS, m http.Handler, origin, key string, allowed ...string) http.Handler {
	localOrigins := []string{origin}
	if addr, ok := strings.CutPrefix(origin, "http://"); ok {
		if host, port, err := net.SplitHostPort(addr); err == nil && port != "" && slices.Contains(loopbackHosts, host) {
			for _, alias := range loopbackHosts {
				localOrigins = append(localOrigins, "http://"+net.JoinHostPort(alias, port))
			}
		}
	}
	static := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			if strings.HasSuffix(r.URL.Path, ".js") {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			}
			static.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			local := slices.Contains(localOrigins, origins[0])
			if len(origins) != 1 || !local && !slices.Contains(allowed, origins[0]) {
				fail(w, 403, "origin")
				return
			}
			if !local {
				w.Header().Set("Access-Control-Allow-Origin", origins[0])
				w.Header().Add("Vary", "Origin")
				if r.Method == http.MethodOptions {
					w.Header().Set("Access-Control-Allow-Headers", "X-Seancer-Key, Content-Type")
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		if subtle.ConstantTimeCompare([]byte(key), []byte(r.Header.Get("X-Seancer-Key"))) != 1 {
			fail(w, 401, "unauthorized_ui")
			return
		}
		m.ServeHTTP(w, r)
	})
}

func send(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	send(w, map[string]any{"error_code": code})
}
