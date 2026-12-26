package router

import (
	"testing"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func TestRelayOrder(t *testing.T) {
	ctx := t.Context()
	st, e := state.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	r := Router{State: st}
	a := config.Server{Name: "first", URL: "https://a"}
	b := config.Server{Name: "second", URL: "https://b"}
	list := []config.Server{a, b, {Name: "explicit"}, {Name: "second.blocked"}}
	for _, v := range []config.Server{b, a} {
		i := proto.Info{InstanceID: v.Name, User: "user", Features: []string{"relays"}, Relays: []proto.RelayInfo{{Name: "worker"}, {Name: "explicit"}, {Name: "blocked"}, {Name: "../bad"}}}
		if e = r.Bind(ctx, v, i, false); e != nil {
			t.Fatal(e)
		}
	}
	got, e := r.Relays(ctx, list)
	if e != nil || len(got) != 3 || got[0].Name != "worker" || got[0].RelayVia != "first" || got[2].Name != "second.worker" || got[2].URL != "https://b/v1/relays/worker" || got[2].Discover() {
		t.Fatal(got, e)
	}
	list[0].DiscoverRelays = new(false)
	got, e = r.Relays(ctx, list)
	if e != nil || len(got) != 2 || got[0].Name != "worker" || got[0].RelayVia != "second" {
		t.Fatal(got, e)
	}
}
