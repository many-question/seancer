package storage

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

const page = 1000

func (s *Files) List(ctx context.Context, uid, dir, after string) (proto.ListFilesResponse, error) {
	out := proto.ListFilesResponse{Items: []proto.File{}}
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return out, err
	}
	defer unlock()
	if dir == "" {
		rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT name,size_bytes,sha256,modified_at FROM data_files
 WHERE user_id=? AND name>? ORDER BY name LIMIT ?`, uid, after, page+1)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var f proto.File
			var stamp string
			if err = rows.Scan(&f.Path, &f.SizeBytes, &f.SHA256, &stamp); err != nil {
				return out, err
			}
			if f.ModifiedAt, err = time.Parse(time.RFC3339Nano, stamp); err != nil {
				return out, err
			}
			out.Items = append(out.Items, f)
		}
		if err = rows.Err(); err != nil {
			return out, err
		}
	} else {
		dir = strings.TrimSuffix(dir, "/")
		if simple(dir) {
			return out, fs.ErrNotExist
		}
		rel, _, err := s.resolve(ctx, uid, dir)
		if err != nil {
			return out, err
		}
		home, err := os.OpenRoot(filepath.Join(s.root, "users", uid, "home"))
		if err != nil {
			return out, err
		}
		defer home.Close()
		fi, err := checked(home, rel)
		if err != nil {
			return out, err
		}
		if !fi.IsDir() {
			return out, fs.ErrNotExist
		}
		// Only declared output directories are addressable as a single input.
		dirs := map[string]bool{}
		if strings.Count(rel, "/") == 1 {
			var raw string
			if err := s.db.ReadDB().QueryRowContext(ctx, "SELECT coalesce(result_json,'{}') FROM tasks WHERE user_id=? AND task_id=?", uid, strings.Split(rel, "/")[1]).Scan(&raw); err != nil {
				return out, err
			}
			var result struct{ Outputs map[string]string }
			if err := json.Unmarshal([]byte(raw), &result); err != nil {
				return out, err
			}
			for _, p := range result.Outputs {
				dirs[p] = true
			}
		}
		// Depth-first walk order differs from byte order (a/x and a.txt).
		// Keep only the smallest page and one lookahead between batches.
		trim := func() {
			slices.SortFunc(out.Items, func(a, b proto.File) int { return strings.Compare(a.Path, b.Path) })
			if len(out.Items) > page+1 {
				out.Items = out.Items[:page+1]
			}
		}
		err = fs.WalkDir(home.FS(), rel, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if p <= after || !(e.Type().IsRegular() || e.IsDir() && dirs[p]) || !valid(p) {
				return nil
			}
			if len(out.Items) == 2*page {
				trim()
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			f := proto.File{Path: p, SizeBytes: info.Size(), ModifiedAt: info.ModTime().UTC()}
			if e.IsDir() {
				f.Type = "dir"
				f.SizeBytes = 0
			}
			out.Items = append(out.Items, f)
			return nil
		})
		if err != nil {
			return out, err
		}
		trim()
	}
	if len(out.Items) > page {
		out.Items = out.Items[:page]
		out.Truncated = true
	}
	return out, nil
}
