package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
)

var Unstable = errors.New("parent input changed during snapshot; close writers or publish by atomic rename before submitting")
var InvalidInput = errors.New("invalid_input")

type metadata struct {
	Path, Inode    string
	Size, Modified int64
	Directory      bool
}

func manifest(ctx context.Context, r *os.Root, src string) ([]metadata, error) {
	if _, err := checked(r, src); err != nil {
		return nil, err
	}
	var out []metadata
	err := fs.WalkDir(r.FS(), src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !valid(p) || (!fi.IsDir() && !fi.Mode().IsRegular()) {
			return Invalid
		}
		out = append(out, metadata{strings.TrimPrefix(strings.TrimPrefix(p, src), "/"), inode(fi), fi.Size(), fi.ModTime().UnixNano(), fi.IsDir()})
		return ctx.Err()
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Unstable
	}
	return out, err
}

func cloneFile(dst, src *os.File) error {
	const ficlone = 0x40049409
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, dst.Fd(), ficlone, src.Fd())
	if errno != 0 {
		return errno
	}
	return nil
}

func digest(f *os.File, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, size))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", Unstable
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func snapshot(r *os.Root, src, dst string, m metadata, clone func(*os.File, *os.File) error) (string, error) {
	in, err := r.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || inode(fi) != m.Inode || fi.Size() != m.Size || fi.ModTime().UnixNano() != m.Modified {
		return "", Unstable
	}
	out, err := r.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if err = clone(out, in); err != nil {
		switch err {
		case syscall.EOPNOTSUPP, syscall.EXDEV, syscall.EINVAL, syscall.ENOTTY, syscall.ENOSYS, syscall.EPERM:
			n, err := io.Copy(out, io.LimitReader(in, m.Size))
			if err != nil {
				return "", err
			}
			if n != m.Size {
				return "", Unstable
			}
		default:
			return "", err
		}
	}
	if err = out.Chmod(0444); err != nil {
		return "", err
	}
	if err = out.Sync(); err != nil {
		return "", err
	}
	sum, err := digest(out, m.Size)
	if err != nil {
		return "", err
	}
	actual, err := digest(in, m.Size)
	if err != nil {
		return "", err
	}
	fi, err = out.Stat()
	if err != nil {
		return "", err
	}
	if actual != sum || fi.Size() != m.Size {
		return "", Unstable
	}
	return sum, nil
}

type snapshotRef struct {
	path, sum      string
	size, modified int64
}

// A second input may name the same file directly or via a directory.
// Link only to the already independent snapshot, never to a parent inode.
func (p *PinStage) copyParent(src, dst string, m metadata) (string, int64, error) {
	if prev, ok := p.snapshots[m.Inode]; ok {
		if prev.size != m.Size || prev.modified != m.Modified {
			return "", 0, Unstable
		}
		f, err := p.root.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return "", 0, err
		}
		defer f.Close()
		actual, err := digest(f, m.Size)
		if err != nil || actual != prev.sum {
			return "", 0, Unstable
		}
		return prev.sum, 0, p.root.Link(prev.path, dst)
	}
	sum, err := snapshot(p.root, src, dst, m, cloneFile)
	if err != nil {
		return "", 0, err
	}
	p.snapshots[m.Inode] = snapshotRef{dst, sum, m.Size, m.Modified}
	return sum, m.Size, nil
}

// Never chmod hard-linked source files. Only independent copies and private
// directories belong to this operation.
func (p *PinStage) stageTree(ctx context.Context, src, dst string, parent bool) ([]pinFile, int64, error) {
	r := p.root
	s := p.files
	before, err := manifest(ctx, r, src)
	if err != nil {
		return nil, 0, err
	}
	var files []pinFile
	var dirs []string
	var total int64
	for _, m := range before {
		if err = ctx.Err(); err != nil {
			return nil, 0, err
		}
		from, to := src, dst
		if m.Path != "" {
			from += "/" + m.Path
			to += "/" + m.Path
		}
		if m.Directory {
			if err = r.Mkdir(to, 0700); err != nil {
				return nil, 0, err
			}
			dirs = append(dirs, to)
			continue
		}
		var sum string
		if parent {
			var n int64
			sum, n, err = p.copyParent(from, to, m)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return nil, 0, Unstable
			}
			total += n
		} else {
			err = r.Link(from, to)
		}
		if err != nil {
			return nil, 0, err
		}
		fi, err := r.Lstat(to)
		if err != nil {
			return nil, 0, err
		}
		if !fi.Mode().IsRegular() || (!parent && inode(fi) != m.Inode) {
			return nil, 0, Invalid
		}
		files = append(files, pinFile{m.Path, inode(fi), sum, m.Size})
	}
	if parent {
		if s.checkpoint != nil {
			s.checkpoint("snapshot")
		}
		after, err := manifest(ctx, r, src)
		if err != nil || !slices.Equal(before, after) {
			return nil, 0, Unstable
		}
	}
	for _, dir := range slices.Backward(dirs) {
		if err = r.Chmod(dir, 0555); err != nil {
			return nil, 0, err
		}
		if err = syncDir(r, dir); err != nil {
			return nil, 0, err
		}
	}
	return files, total, nil
}

// Read-only trees need writable directories for unlink, including after
// a crash halfway through sealing a snapshot or cache entry.
func removeTree(r *os.Root, p string) error {
	err := fs.WalkDir(r.FS(), p, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return r.Chmod(name, 0700)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return r.RemoveAll(p)
}
