package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/proto"
)

func (r remote) download(ctx context.Context, p, dst string, limit int64) (bool, error) {
	d, err := r.GetFile(ctx, proto.GetFileRequest{Path: p})
	if err != nil {
		return false, err
	}
	defer d.Body.Close()
	if limit >= 0 && d.ContentLength > limit {
		return false, nil
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), ".seancer-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	var reader io.Reader = d.Body
	if limit >= 0 && limit < 1<<63-1 {
		reader = io.LimitReader(reader, limit+1)
	}
	n, err := io.Copy(f, reader)
	closeErr := f.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if limit >= 0 && n > limit {
		return false, nil
	}
	if d.ContentLength >= 0 && n != d.ContentLength {
		return false, io.ErrUnexpectedEOF
	}
	if limit >= 0 {
		// Publish auto downloads atomically without replacing a concurrent writer.
		err = os.Link(f.Name(), dst)
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return err == nil, err
	}
	return true, os.Rename(f.Name(), dst)
}

func (c *command) fetch(ctx context.Context, r remote, t proto.Task, outputs map[string]object) error {
	mode := c.get("fetch")
	if mode == "" || mode == "none" {
		return nil
	}
	dir := c.get("o")
	if dir == "" {
		dir = "."
	}
	names := strings.Split(strings.Join(c.flags["fetch"], ","), ",")
	files := map[string]proto.File{}
	limit := int64(-1)
	if mode == "auto" {
		limit = int64(c.Config.Client.AutoFetch)
	}
	if len(outputs) > 0 {
		list, err := pack.List(ctx, r.Client, strings.TrimSuffix(t.Dir, "/"))
		if err != nil {
			return err
		}
		for _, f := range list {
			files[f.Path] = f
		}
	}
	if mode != "auto" && mode != "all" {
		for _, k := range names {
			if outputs[k] == nil {
				return invalid("unknown output " + k)
			}
			if files[t.Result.Outputs[k]].Type == "dir" {
				return invalid("output " + k + " is a directory, use its ref as a same-server input")
			}
		}
	}
	used := map[string]string{}
	for k, out := range outputs {
		if mode != "auto" && mode != "all" && !slices.Contains(names, k) {
			continue
		}
		p := t.Result.Outputs[k]
		f := files[p]
		if f.Type == "dir" {
			out["skipped"] = "directory"
			continue
		}
		if limit >= 0 && f.SizeBytes > limit {
			continue
		}
		base := path.Base(p)
		if !filepath.IsLocal(base) || strings.ContainsAny(base, "\\:") {
			return errors.New("invalid output name")
		}
		dst := filepath.Join(dir, base)
		if mode == "auto" {
			if _, err := os.Lstat(dst); err == nil {
				alt := pack.WithSuffix(base, t.ID)
				if !filepath.IsLocal(alt) || strings.ContainsAny(alt, "/\\:") {
					return errors.New("invalid output name")
				}
				dst = filepath.Join(dir, alt)
				if _, err = os.Lstat(dst); err == nil {
					continue
				}
			}
		}
		if old := used[dst]; old != "" && old != p {
			return invalid("duplicate output filename " + base)
		}
		used[dst] = p
		saved, err := r.download(ctx, p, dst, limit)
		if err != nil {
			return err
		}
		if saved {
			out["local"] = dst
		}
	}
	return nil
}

var taskRoot = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}/tsk_[A-Za-z0-9_-]+/?$`)

func (c *command) files(ctx context.Context) (object, error) {
	a := c.args
	if len(a) < 2 || len(a) > 3 {
		return nil, invalid("expected files ls|get|put|rm and paths")
	}
	op, ref := a[0], a[1]
	local := c.get("o")
	switch op {
	case "put":
		if len(a) != 3 {
			return nil, invalid("files put <local> <server>:<name>")
		}
		local, ref = a[1], a[2]
	case "get":
		if len(a) == 3 {
			local = a[2]
		}
	case "ls", "rm":
		if len(a) != 2 {
			return nil, invalid("expected one remote path")
		}
	default:
		return nil, invalid("unknown files operation")
	}
	name, p, ok := strings.Cut(ref, ":")
	if !ok || len(name) < 2 || p == "" && op != "ls" {
		return nil, invalid("expected server:path")
	}
	if data, explicit := strings.CutPrefix(p, "data/"); explicit {
		if strings.Contains(data, "/") || c.has("r") {
			return nil, invalid("data/ requires a single filename")
		}
		p = data
	}
	if c.has("r") {
		if op != "rm" || !taskRoot.MatchString(p) {
			return nil, invalid("-r requires kind/tsk_id")
		}
		p = strings.TrimSuffix(p, "/") + "/"
	}
	if p == "" && op != "ls" {
		return nil, invalid("empty remote path")
	}
	if op == "put" && strings.Contains(p, "/") {
		return nil, invalid("uploads require a single filename")
	}
	if p != "" && (strings.Contains(p, "\\") || path.Clean(p) != strings.TrimSuffix(p, "/") || !filepath.IsLocal(p)) {
		return nil, invalid("invalid remote path")
	}
	r, err := c.connect(ctx, name)
	if err != nil {
		return nil, err
	}
	data := object{"ref": name + ":" + p}
	switch op {
	case "ls":
		list, e := pack.List(ctx, r.Client, strings.TrimSuffix(p, "/"))
		if e != nil {
			return nil, e
		}
		for i := range list {
			list[i].Path = name + ":" + list[i].Path
		}
		data["files"] = list
	case "put":
		f, e := os.Open(local)
		if e != nil {
			return nil, invalid(e)
		}
		defer f.Close()
		file, _, e := r.PutFile(ctx, proto.PutFileRequest{Name: p, Body: f})
		if e != nil {
			return nil, e
		}
		if file.Path != p || len(file.SHA256) != 64 {
			return nil, errors.New("invalid upload receipt")
		}
		err = c.State.TouchUpload(ctx, r.info.InstanceID, r.info.User, p, file.SHA256, file.SizeBytes)
		data["sha256"] = file.SHA256
	case "get":
		if local == "" {
			local = path.Base(p)
		}
		if st, e := os.Stat(local); e == nil && st.IsDir() {
			local = filepath.Join(local, path.Base(p))
		}
		_, err = r.download(ctx, p, local, -1)
		data["local"] = local
	case "rm":
		_, err = r.DeleteFile(ctx, proto.DeleteFileRequest{Path: p})
	}
	return data, err
}

func (c *command) logs(ctx context.Context, r remote, t proto.Task) (object, error) {
	tail := -1
	if c.has("tail") {
		n, e := strconv.Atoi(c.get("tail"))
		if e != nil || n < 0 {
			return nil, invalid("invalid tail")
		}
		tail = n
	}
	if c.has("follow") {
		return nil, c.followLog(ctx, r, t, tail)
	}
	if t.Log == nil || tail == 0 {
		return object{"log": ""}, nil
	}
	b, _, err := r.ReadLog(ctx, *t.Log, tail)
	if err != nil {
		return nil, err
	}
	return object{"log": string(b)}, nil
}

func (c *command) followLog(ctx context.Context, r remote, t proto.Task, tail int) error {
	var offset int64
	for {
		done := router.TaskExitCode(t) != 4
		if t.Log != nil {
			if tail >= 0 {
				b, size, err := r.ReadLog(ctx, *t.Log, tail)
				if err != nil {
					return err
				}
				offset = size
				if tail > 0 {
					if _, err = c.out.Write(b); err != nil {
						return err
					}
				}
				tail = -1
			}
			n, err := r.AppendLog(ctx, *t.Log, offset, c.out)
			if err != nil {
				return err
			}
			offset += n
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		next, err := r.GetTask(ctx, proto.GetTaskRequest{ID: t.ID})
		if err != nil {
			return err
		}
		t = next
	}
}
