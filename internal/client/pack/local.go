package pack

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
)

type File struct {
	Source, Name, SHA256 string
	Size                 int64
	Entry                string
	References
	local     string
	temporary bool
	remote    *api.Client
}

func (f File) Close() error {
	if f.temporary {
		return os.Remove(f.local)
	}
	return nil
}

// Local snapshots directories and hashes regular files from their contents.
func Local(ctx context.Context, db *state.Store, name string) (File, error) {
	return Prepare(ctx, db, name, config.Pack{})
}

func Prepare(ctx context.Context, db *state.Store, name string, policy config.Pack) (File, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return File{}, err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return File{}, err
	}
	f := File{Source: abs, Name: filepath.Base(abs), Size: info.Size(), local: abs}
	if info.IsDir() {
		f.Name += ".tar"
		return stage(f, func(w io.Writer) error { return archive(ctx, w, abs) })
	}
	if !info.Mode().IsRegular() {
		return File{}, fmt.Errorf("not a regular file: %s", abs)
	}
	if netlist(abs) {
		f, err = bundle(ctx, f, policy)
		if err != nil || f.temporary {
			return f, err
		}
	}
	mt := info.ModTime().UnixNano()
	h := sha256.New()
	if err = copyFile(h, abs); err != nil {
		return File{}, err
	}
	f.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	if db != nil {
		err = db.PutDigest(ctx, abs, f.Size, mt, f.SHA256)
	}
	return f, err
}

func stage(f File, write func(io.Writer) error) (File, error) {
	tmp, err := os.CreateTemp("", "seancer-*")
	if err != nil {
		return File{}, err
	}
	f.local, f.temporary = tmp.Name(), true
	h := sha256.New()
	err = write(io.MultiWriter(tmp, h))
	if err == nil {
		f.Size, err = tmp.Seek(0, io.SeekCurrent)
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		f.Close()
		return File{}, err
	}
	f.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	return f, nil
}

func copyFile(w io.Writer, name string) error {
	in, err := os.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(w, in)
	return err
}

type ignoreRules []string

func readIgnore(root string) (ignoreRules, error) {
	raw, err := os.ReadFile(filepath.Join(root, ".seancerignore"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return strings.Split(string(raw), "\n"), nil
}

func (patterns ignoreRules) ignored(name string, dir bool) (bool, error) {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") || strings.HasSuffix(p, "/") && !dir {
			continue
		}
		p = strings.TrimSuffix(p, "/")
		target := name
		if !strings.Contains(p, "/") {
			target = path.Base(name)
		}
		match, e := path.Match(strings.TrimPrefix(p, "/"), target)
		if e != nil {
			return false, e
		}
		if match {
			return true, nil
		}
	}
	return false, nil
}

func archive(ctx context.Context, w io.Writer, root string) error {
	patterns, err := readIgnore(root)
	if err != nil {
		return err
	}
	var names []string
	err = fs.WalkDir(os.DirFS(root), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." || name == ".seancerignore" {
			return nil
		}
		skip, e := patterns.ignored(name, d.IsDir())
		if e != nil {
			return e
		}
		if skip {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			name += "/"
		} else if !d.Type().IsRegular() || !valid(name) {
			return fmt.Errorf("unsupported archive entry %s", name)
		}
		names = append(names, name)
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	return writeTar(ctx, w, root, names, nil)
}

func writeTar(ctx context.Context, w io.Writer, root string, names []string, contents map[string]string) error {
	slices.Sort(names)
	tw := tar.NewWriter(w)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := tar.Header{Name: name, ModTime: time.Unix(0, 0), Mode: 0644, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		full := filepath.Join(root, filepath.FromSlash(name))
		data, staged := contents[name]
		if staged {
			h.Size = int64(len(data))
		} else if strings.HasSuffix(name, "/") {
			h.Mode, h.Typeflag = 0755, tar.TypeDir
		} else {
			info, e := os.Lstat(full)
			if e != nil {
				return e
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("changed file %s", name)
			}
			h.Size = info.Size()
		}
		if err := tw.WriteHeader(&h); err != nil {
			return err
		}
		if staged {
			if _, err := io.WriteString(tw, data); err != nil {
				return err
			}
		} else if h.Typeflag == tar.TypeReg {
			if err := copyFile(tw, full); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}
