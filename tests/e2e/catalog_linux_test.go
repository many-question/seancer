package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestAdapterCatalog(t *testing.T) {
	ctx := t.Context()
	d := start(t, binary(t, "seancerd"), 4)
	d.stop()
	dir := t.TempDir()
	cli := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	cli.write(server("aa", d.url, d.key))
	file := filepath.Join(dir, "catalog.json")
	names := []string{"sim.spectre", "layout.calibre-drc", "layout.calibre-lvs", "layout.calibre-pex"}
	for _, name := range names {
		folder := filepath.Join(dir, name)
		check(t, os.Mkdir(folder, 0700))
		for _, filename := range []string{"manifest.json", "run.py"} {
			data, e := os.ReadFile(filepath.Join("../../adapters", name, filename))
			check(t, e)
			if filename == "manifest.json" {
				var manifest obj
				check(t, json.Unmarshal(data, &manifest))
				env := manifest["env"].(obj)
				env[manifest["catalog_watch_env"].(string)] = file
				data, e = json.Marshal(manifest)
				check(t, e)
			}
			check(t, os.WriteFile(filepath.Join(folder, filename), data, 0700))
		}
	}
	raw, e := os.ReadFile(d.conf)
	check(t, e)
	check(t, os.WriteFile(d.conf, append(raw, fmt.Sprintf("\n[kinds]\nmanifest_dirs=[%q]\n", dir)...), 0600))
	d.serve()
	for i, key := range []string{"tt", "ff"} {
		section := obj{"default_rule": key, "rules": obj{key: obj{"file": "private.rule", "source_added": "private.cdl"}}}
		data, e := json.Marshal(obj{"demo_pdk": obj{"root": "/srv/private", "corners": obj{key: obj{}}, "drc": section, "lvs": section, "pex": section}})
		check(t, e)
		check(t, os.WriteFile(file, data, 0600))
		stamp := time.Unix(1700000000+int64(i), 0)
		check(t, os.Chtimes(file, stamp, stamp))
		list, e := d.Kinds(ctx)
		check(t, e)
		catalogs := map[string]json.RawMessage{}
		for _, kind := range list.Items {
			catalogs[kind.Kind] = kind.Catalog
		}
		for _, name := range names {
			k, e := d.Kind(ctx, proto.KindRequest{Kind: name})
			check(t, e)
			v := cli.run(0, "kind", name)["kinds"].(obj)[name+"@1"].(obj)["aa"].(obj)
			cliData, e := json.Marshal(v["catalog"])
			check(t, e)
			if !bytes.Equal(k.Catalog, catalogs[name]) || !bytes.Equal(k.Catalog, cliData) || !bytes.Contains(cliData, []byte(`"`+key+`"`)) {
				t.Fatalf("%s: %s %s %s", name, k.Catalog, catalogs[name], cliData)
			}
			wire, e := json.Marshal(v)
			check(t, e)
			for _, private := range []string{"private.rule", "private.cdl", "/srv/private", "catalog_exec", "catalog_watch_env", dir} {
				if bytes.Contains(wire, []byte(private)) {
					t.Fatalf("%s exposed site data", name)
				}
			}
		}
	}
}
