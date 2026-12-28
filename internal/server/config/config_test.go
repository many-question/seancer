package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.toml")
	for _, tc := range []struct {
		extra string
		valid bool
	}{
		{"[backend]\nisolation='cgroup_bwrap'\n[limits.service]\ncpu=7", true},
		{"[backend]\nisolation='anything'", false}, {"[limits]\nstorage_bytes=0", false},
		{"[limits.call]\nmemory_mb=-1", false}, {"[price]\nstorage_per_gb_min=nan", false},
		{"[price]\ncpu_per_core_min=-1", false}, {"[kinds]\nenable_builtin_echo=false", false},
		{"[limits]\nunknown=1", false},
		{"[budget]\ncap=1\nrefill_period_s=1", false},
		{"[budget]\ncap=1\nrefill_period_s=1\nrefill_amount=nan", false},
		{"[budget]\ncap=inf", false},
		{"[budget]\ncap=100\nrefill_amount=100\nrefill_period_s=86400\nrefill_anchor='not-a-time'", false},
		{"[budget]\ncap=100\nrefill_amount=100\nrefill_period_s=86400\nrefill_anchor='2026-01-01T00:00:00.5+08:00'", false},
		{"[budget]\ncap=100\nrefill_amount=100\nrefill_period_s=86400\nrefill_anchor='2026-01-01T00:00:00+08:00'\n[limits.service]\ncpu=7", true},
		{"[limits]\nmax_user_cpu=-1", false}, {"[limits]\nmax_user_memory_mb=-1", false},
	} {
		if err := os.WriteFile(path, []byte("[server]\nlisten='localhost:8888'\ndata_root='data'\n"+tc.extra), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path)
		if (err == nil) != tc.valid || tc.valid && c.Limits.Service.CPU != 7 {
			t.Fatalf("%q: %v %+v", tc.extra, err, c)
		}
	}
}

func TestRelayConfig(t *testing.T) {
	t.Setenv("GW_KEY", "internal-secret")
	file := filepath.Join(t.TempDir(), "server.toml")
	load := func(extra string) (Config, error) {
		if e := os.WriteFile(file, []byte("[server]\nlisten='localhost:8080'\ndata_root='data'\n"+extra), 0600); e != nil {
			t.Fatal(e)
		}
		return Load(file)
	}
	const valid = "[[relays]]\nname='ab'\nurl='https://example.org/'\ngateway_key_env='GW_KEY'\n"
	const cluster = "cluster_wallet=true\n"
	const worker = "[gateway]\nenabled=true\nkey_env='GW_KEY'\n"
	const budget = "[budget]\ncap=2.0\nrefill_amount=1.0\nrefill_period_s=10\n"
	for _, ok := range []string{worker, valid + budget, worker + valid + "disabled=true\n"} {
		if _, err := load(cluster + ok); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", budget, valid, worker + valid, worker + budget, worker + "[budget]\nrefill_anchor='2026-01-01T00:00:00Z'", valid + "disabled=true\n" + budget} {
		if _, err := load(cluster + bad); err == nil {
			t.Fatal("invalid cluster role", bad)
		}
	}
	c, err := load(valid + "[[relays]]\nname='cd'\nurl='http://other'\ndisabled=true\n[gateway]\nenabled=true\nkey_env='GW_KEY'")
	if err != nil || c.Gateway.Key != "internal-secret" || c.Relays[0].GatewayKey != c.Gateway.Key || strings.Contains(fmt.Sprintf("%+v %#v", c, c), "internal-secret") {
		t.Fatal("invalid keys or redaction", err)
	}
	i := c.Info("id", "a", 1)
	if len(i.Relays) != 1 || i.Relays[0].Name != "ab" || i.Features[0] != "relays" {
		t.Fatal(i)
	}
	for _, bad := range []string{valid + valid, valid + "gateway_key='bad'", strings.Replace(valid, "ab", "a", 1), strings.Replace(valid, "ab", "a/b", 1), strings.Replace(valid, "https://", "https://user@", 1), strings.Replace(valid, "GW_KEY", "MISSING_KEY_FOR_TEST", 1), "[gateway]\nenabled=true", "[gateway]\nenabled=true\nkey='x'\nkey_env='GW_KEY'"} {
		if _, e := load(bad); e == nil {
			t.Fatal("invalid relay accepted")
		}
	}
}

func TestPriceTiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.toml")
	load := func(tiers string) (Config, error) {
		if err := os.WriteFile(path, []byte("[server]\nlisten='localhost:8080'\ndata_root='data'\n"+tiers), 0600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	c, err := load("")
	if err != nil || c.Price.MultiplierFor(2) != 1 {
		t.Fatal(c.Price, err)
	}
	const tier = "[[price.tiers]]\nmin_load=%s\nmultiplier=%s\n"
	low := fmt.Sprintf(tier, "0.5", "2.0")
	c, err = load(fmt.Sprintf(tier, "0.8", "4.0") + low)
	if err != nil || len(c.Price.Tiers) != 2 || c.Price.Tiers[0].MinLoad != 0.5 {
		t.Fatal(c.Price, err)
	}
	for ratio, want := range map[float64]float64{0: 1, .5: 2, .79: 2, .8: 4, 2: 4} {
		if got := c.Price.MultiplierFor(ratio); got != want {
			t.Fatalf("load %g: got %g want %g", ratio, got, want)
		}
	}
	bad := []string{low + low}
	for _, v := range []string{"0.0", "-1.0", "nan", "inf", "-inf"} {
		bad = append(bad, fmt.Sprintf(tier, v, "1.0"), fmt.Sprintf(tier, "1.0", v))
	}
	for _, s := range bad {
		if _, err := load(s); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
}
