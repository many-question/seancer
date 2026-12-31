package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/proto"
)

func (c *command) servers(ctx context.Context) (object, error) {
	var kind string
	var version *string
	var err error
	if c.name == "kind" {
		if len(c.args) != 1 {
			return nil, invalid("expected kind[@version]")
		}
		kind, version, err = pack.SplitKind(c.args[0])
		if err != nil {
			return nil, invalid(err)
		}
	} else if len(c.args) > 0 {
		return nil, invalid("unexpected argument " + c.args[0])
	}
	labels := map[string]string{}
	for _, s := range c.flags["label"] {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return nil, invalid("expected label k=v")
		}
		labels[k] = v
	}
	purge := proto.PurgeRequest{Cancel: c.has("cancel"), Delete: []string{}}
	if c.name == "purge" {
		if !c.has("yes") || c.has("server") == c.has("all-servers") {
			return nil, invalid("purge requires --yes and exactly one of --server or --all-servers")
		}
		if c.has("delete") {
			purge.Delete = strings.Split(c.get("delete"), ",")
		}
		if len(labels) > 0 {
			purge.Labels = &labels
		}
		b, _ := json.Marshal(purge)
		if err = proto.DecodeRequest(b, &purge); err != nil {
			return nil, invalid(err)
		}
	}
	var usage proto.UsageRequest
	if c.has("since") {
		t, e := time.Parse(time.RFC3339, c.get("since"))
		if e != nil {
			return nil, invalid(e)
		}
		usage.Since = &t
	}
	if c.name == "gc" && !c.has("uploads") && !c.has("task-files") {
		return nil, invalid("specify --uploads or --task-files")
	}
	switch proto.State(c.get("state")) {
	case "", proto.Queued, proto.Running, proto.Failed, proto.Canceled, proto.Succeeded:
	default:
		return nil, invalid("invalid task state")
	}
	names, err := c.names(ctx)
	if err != nil {
		return nil, err
	}
	servers := object{}
	type sharedWallet struct {
		User    string             `json:"user"`
		Servers []string           `json:"servers"`
		Budget  *proto.BudgetUsage `json:"budget"`
	}
	groups := map[[2]string]*sharedWallet{}
	accounts := map[string]int{}
	kinds := map[string]object{}
	tasks := []object{}
	var first error
	seen := map[[2]string]bool{}
	for _, name := range names {
		r, e := c.connect(ctx, name)
		if e == nil {
			if c.has("include-relays") {
				id := [2]string{r.info.InstanceID, r.info.User}
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			switch c.name {
			case "servers":
				servers[name] = r.info
			case "usage":
				var u proto.Usage
				u, e = r.Usage(ctx, usage)
				servers[name] = u
				if b := u.Budget; e == nil && b != nil && b.Shared && b.WalletID != "" {
					key := [2]string{b.WalletID, r.info.User}
					w := groups[key]
					if w == nil {
						w = &sharedWallet{User: r.info.User, Budget: b}
						groups[key] = w
						accounts[b.WalletID]++
					}
					if r.info.InstanceID == b.WalletID || (w.Budget.NextRefillAt.IsZero() && !b.NextRefillAt.IsZero()) {
						w.Budget = b
					}
					w.Servers = append(w.Servers, name)
				}
			case "gc":
				servers[name], e = c.gc(ctx, r)
			case "purge":
				servers[name], e = r.Purge(ctx, purge)
			case "ls":
				var list []proto.Task
				list, e = r.AllTasks(ctx, proto.ListTasksRequest{Kind: c.get("kind"), State: proto.State(c.get("state")), Labels: labels})
				for _, t := range list {
					row := object{
						"handle": name + "/" + t.ID, "kind": t.Kind, "kind_version": t.KindVersion,
						"mode": t.Mode, "state": t.State, "labels": t.Labels,
						"created_at": t.CreatedAt, "started_at": t.StartedAt, "ended_at": t.EndedAt,
						"message": t.Message, "usage": t.Usage, "parent": t.Parent, "after": t.After,
					}
					if t.Result != nil {
						row["verdict"] = t.Result.Verdict
					}
					tasks = append(tasks, row)
				}
			case "kind", "kinds":
				var list proto.KindsResponse
				list, e = r.Kinds(ctx)
				for _, k := range list.Items {
					key := k.Kind
					var value any = k.Version
					if kind != "" {
						if k.Kind != kind || version != nil && (k.Version == nil || *version != *k.Version) {
							continue
						}
						if k.Version != nil {
							key += "@" + *k.Version
						}
						value, e = r.Kind(ctx, proto.KindRequest{Kind: kind})
						if e != nil {
							break
						}
					}
					if kinds[key] == nil {
						kinds[key] = object{}
					}
					kinds[key][name] = value
				}
			}
		}
		if e != nil {
			servers[name] = response(object{"info": r.info}, e)
			if first == nil || router.ExitCode(e) == 2 {
				first = e
			}
			if !c.has("quiet") {
				fmt.Fprintln(c.stderr, name, e)
			}
		}
	}
	data := object{"servers": servers}
	if len(groups) > 0 {
		wallets := map[string]*sharedWallet{}
		for key, w := range groups {
			id := key[0]
			if accounts[id] > 1 {
				id += "/" + w.User
			}
			wallets[id] = w
			slices.Sort(w.Servers)
		}
		data["shared_wallets"] = wallets
	}
	if c.name == "ls" {
		data["tasks"] = tasks
	}
	if c.name == "kind" || c.name == "kinds" {
		data["kinds"] = kinds
		if first == nil && kind != "" && len(kinds) == 0 {
			return data, invalid("kind or version unavailable")
		}
	}
	return data, first
}

func (c *command) gc(ctx context.Context, r remote) (object, error) {
	uploads, err := duration(c.get("uploads"), 0)
	if err != nil {
		return nil, err
	}
	outputs, err := duration(c.get("task-files"), 0)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tasks, err := r.AllTasks(ctx, proto.ListTasksRequest{})
	if err != nil {
		return nil, err
	}
	// Build the complete live set before the first deletion, including
	// references from queued tasks on later pages.
	live := map[string]bool{}
	last := map[string]time.Time{}
	for _, t := range tasks {
		for _, in := range t.Inputs {
			p := strings.TrimPrefix(in.File, "data/")
			if router.TaskExitCode(t) == 4 || t.EndedAt == nil {
				live[p] = true
				parts := strings.SplitN(p, "/", 3)
				if len(parts) == 3 {
					live[parts[0]+"/"+parts[1]+"/"] = true
				}
			} else if last[p].Before(*t.EndedAt) {
				last[p] = *t.EndedAt
			}
		}
	}
	paths := []string{}
	remove := func(p string) error {
		if !c.has("dry-run") {
			if _, e := r.DeleteFile(ctx, proto.DeleteFileRequest{Path: p}); e != nil {
				return e
			}
		}
		paths = append(paths, r.name+":"+p)
		return nil
	}
	if c.has("uploads") {
		rows, e := c.State.Uploads(ctx, r.info.InstanceID, r.info.User)
		if e != nil {
			return nil, e
		}
		files, e := pack.List(ctx, r.Client, "")
		if e != nil {
			return nil, e
		}
		hashes := map[string]string{}
		for _, f := range files {
			hashes[f.Path] = f.SHA256
		}
		for _, u := range rows {
			p := u.RemotePath
			if live[p] || strings.Contains(p, "/") || len(u.SHA256) != 64 || hashes[p] != u.SHA256 || now.Sub(u.LastUsedAt) < uploads || now.Sub(last[p]) < uploads {
				continue
			}
			if e = remove(p); e != nil {
				return nil, e
			}
			if !c.has("dry-run") {
				if e = c.State.DeleteUpload(ctx, r.info.InstanceID, r.info.User, p, u.SHA256); e != nil {
					return nil, e
				}
			}
		}
	}
	if c.has("task-files") {
		for _, t := range tasks {
			dir := t.Kind + "/" + t.ID + "/"
			if router.TaskExitCode(t) == 4 || t.EndedAt == nil || now.Sub(*t.EndedAt) < outputs || live[dir] || t.Dir != dir {
				continue
			}
			if e := remove(dir); e != nil {
				return nil, e
			}
		}
	}
	return object{"paths": paths, "dry_run": c.has("dry-run")}, nil
}
