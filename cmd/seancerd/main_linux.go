package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/many-question/seancer/internal/server/api"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/janitor"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

var version = "dev"
var commit = "unknown"

func main() {
	backend.MaybeRunWrapper()
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		fmt.Printf("seancerd %s (commit %s)\n", version, commit)
		return nil
	}
	var path string
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--reason" && i+1 < len(args):
			rest = append(rest, args[i], args[i+1])
			i++
		case args[i] == "--config" && i+1 < len(args):
			i++
			path = args[i]
		case strings.HasPrefix(args[i], "--config="):
			path = strings.TrimPrefix(args[i], "--config=")
		default:
			rest = append(rest, args[i])
		}
	}
	if path == "" || len(rest) == 0 || (rest[0] != "admin" && (rest[0] != "serve" || len(rest) != 1)) {
		return errors.New("usage: seancerd serve|admin --config <path> [command]")
	}
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	if len(rest) >= 2 && rest[0] == "admin" && rest[1] == "check" {
		if len(rest) != 2 {
			return errors.New("usage: seancerd admin check --config <path>")
		}
		r, err := loadKinds(c)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "kinds": r.Names(), "resources": len(c.Resources)})
	}
	ctx := context.Background()
	db, err := store.Open(ctx, c.Server.DBPath, c.Limits.Storage, c.Price.Storage)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = db.Configure(c); err != nil {
		return err
	}
	files := storage.New(db, c.Server.DataRoot, c.Limits.Upload)
	if rest[0] == "admin" {
		if err = files.Identity(); err != nil {
			return err
		}
		return admin(ctx, c, db, files, rest[1:])
	}
	if c.Budget.Enabled() && c.Price.CPU == 0 && c.Price.Memory == 0 {
		log.Print("budget enabled with zero compute prices")
	}
	// Only one daemon may replay and sweep this root. Admin stays independent.
	if err = os.MkdirAll(c.Server.DataRoot, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(c.Server.DataRoot, "serve.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock data root: %w", err)
	}
	b := &backend.LocalBackend{Grace: time.Duration(c.Backend.Grace) * time.Second}
	registry, err := kinds.New(c.Backend.Isolation, func() error { return b.VerifySandbox(c) })
	if err != nil {
		return err
	}
	if err = registry.Load(c.Kinds.Dirs, c.Kinds.PyRun, c.Server.InternalURL); err != nil {
		return err
	}
	a := scheduler.New(c, db, files, registry, nil)
	j := janitor.New(c, db, files, a)
	if err = j.Recover(ctx, b); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.Server.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	if err = db.Start(ctx, c.Price.Storage); err != nil {
		stop()
		return err
	}
	handler := api.Start(c, db, files, registry, a, b)
	go func() { defer close(done); j.Run(ctx) }()
	defer func() { stop(); <-done }()
	syncers := map[string]func(){}
	startSync := func(next config.Config) {
		if !next.Server.ClusterWallet || next.Gateway.Enabled {
			return
		}
		for _, r := range next.Relays {
			if !r.Disabled && syncers[r.Name] == nil {
				one := next
				one.Relays = []config.Relay{r}
				syncers[r.Name] = handler.StartClusterSync(ctx, one, db)
			}
		}
	}
	startSync(c)
	defer func() {
		for _, stop := range syncers {
			stop()
		}
	}()
	reload := func() error {
		next, err := config.Load(path)
		if err != nil {
			return err
		}
		if err = c.Reloadable(next); err != nil {
			return err
		}
		reg, err := loadKinds(next)
		if err != nil {
			return err
		}
		// Quiesce only changed sources before retiring their accounting rows.
		for _, r := range c.Relays {
			if stop := syncers[r.Name]; stop != nil && !slices.Contains(next.Relays, r) {
				stop()
				delete(syncers, r.Name)
			}
		}
		if err = handler.Reload(ctx, next, reg); err != nil {
			startSync(c)
			return err
		}
		startSync(next)
		c = next
		return nil
	}
	err = serve(ctx, ln, handler, db, reload)
	handler.Detach()
	if err != nil {
		return err
	}
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return db.Tick(drain, true)
}

// Offline checks validate manifests without a sandbox probe. Reload has
// already verified that the isolation settings match the boot-time probe.
func loadKinds(c config.Config) (*kinds.Registry, error) {
	r, err := kinds.New(c.Backend.Isolation, func() error { return nil })
	if err != nil {
		return nil, err
	}
	return r, r.Load(c.Kinds.Dirs, c.Kinds.PyRun, c.Server.InternalURL)
}

func serve(ctx context.Context, ln net.Listener, handler http.Handler, db *store.Store, reload func() error) error {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := srv.Shutdown(drain); err != nil {
				srv.Close()
				return err
			}
			return nil
		case <-hup:
			if err := reload(); err != nil {
				log.Printf("reload rejected: %v", err)
			} else {
				log.Print("configuration reloaded")
			}
		case <-ticker.C:
			ticks++
			if err := db.Tick(ctx, ticks%6 == 0); err != nil {
				log.Printf("heartbeat: %v", err)
			}
		}
	}
}
