package storage

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

type UnpackLimits struct{ Bytes, Files, Single int64 }

func archive(name string) bool {
	return strings.HasSuffix(name, ".tar") || strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".zip")
}

type link struct {
	name, target string
	hard         bool
}
type extractor struct {
	root      *os.Root
	remaining UnpackLimits
	links     []link
}

func safeName(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.ContainsAny(s, "\\:\x00") {
		return false
	}
	for part := range strings.SplitSeq(s, "/") {
		if part == ".." {
			return false
		}
	}
	return strings.Count(path.Clean(s), "/") < 64
}

func (x *extractor) add(name string, kind byte, target string, size int64, body io.Reader) error {
	x.remaining.Files--
	if !safeName(name) || x.remaining.Files < 0 || size < 0 || size > x.remaining.Single || size > x.remaining.Bytes {
		return errors.New("unsafe archive path or unpack limit exceeded")
	}
	name = path.Clean(name)
	if kind != tar.TypeReg && kind != tar.TypeSymlink && size != 0 {
		return Invalid
	}
	if kind == tar.TypeDir {
		return x.root.MkdirAll(name, 0700)
	}
	if err := x.root.MkdirAll(path.Dir(name), 0700); err != nil {
		return err
	}
	switch kind {
	case tar.TypeLink, tar.TypeSymlink:
		if !safeName(target) {
			return errors.New("unsafe link target")
		}
		x.links = append(x.links, link{name, target, kind == tar.TypeLink})
		return nil
	case tar.TypeReg:
		f, err := x.root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		n, err := io.CopyN(f, body, size)
		if err == nil {
			var extra [1]byte
			if _, e := io.ReadFull(body, extra[:]); e != io.EOF {
				err = errors.New("invalid entry size or checksum")
			}
		}
		if err = errors.Join(err, f.Chmod(0444), f.Sync(), f.Close()); err != nil {
			return err
		}
		x.remaining.Bytes -= n
		return nil
	default:
		return errors.New("unsupported archive entry type")
	}
}

func (x *extractor) untar(f io.Reader) error {
	t := tar.NewReader(f)
	for {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err = x.add(h.Name, h.Typeflag, h.Linkname, h.Size, t); err != nil {
			return err
		}
	}
}
func (x *extractor) unzip(f *os.File, size int64) error {
	z, err := zip.NewReader(f, size)
	if err != nil {
		return err
	}
	if int64(len(z.File)) > x.remaining.Files {
		return errors.New("too many archive entries")
	}
	for _, e := range z.File {
		if !safeName(e.Name) {
			return Invalid
		}
		if e.FileInfo().IsDir() {
			if e.UncompressedSize64 != 0 {
				return Invalid
			}
			if err = x.add(e.Name, tar.TypeDir, "", 0, nil); err != nil {
				return err
			}
			continue
		}
		if !e.Mode().IsRegular() && e.Mode().Type() != fs.ModeSymlink {
			return Invalid
		}
		body, err := e.Open()
		if err != nil {
			return err
		}
		if e.Mode().Type() == fs.ModeSymlink {
			var b []byte
			b, err = io.ReadAll(io.LimitReader(body, 4097))
			if err == nil && len(b) > 4096 {
				err = Invalid
			}
			if err == nil {
				err = x.add(e.Name, tar.TypeSymlink, string(b), int64(len(b)), nil)
				x.remaining.Bytes -= int64(len(b))
			}
		} else {
			err = x.add(e.Name, tar.TypeReg, "", int64(e.UncompressedSize64), body)
		}
		if err = errors.Join(err, body.Close()); err != nil {
			return err
		}
	}
	return nil
}

// Defer all links until regular writes finish. os.Root confines even
// multi-hop lookups; reject dangling links, cycles and non-regular hardlinks.
func (x *extractor) seal() (int64, error) {
	for _, l := range x.links {
		if l.hard {
			fi, err := checked(x.root, path.Clean(l.target))
			if err != nil || !fi.Mode().IsRegular() {
				return 0, Invalid
			}
			if err = x.root.Link(path.Clean(l.target), l.name); err != nil {
				return 0, err
			}
		} else if err := x.root.Symlink(l.target, l.name); err != nil {
			return 0, err
		}
	}
	for _, l := range x.links {
		if _, err := x.root.Stat(l.name); err != nil {
			return 0, err
		}
	}
	var size int64
	err := fs.WalkDir(x.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err = x.root.Chmod(p, 0555); err != nil {
				return err
			}
			return syncDir(x.root, p)
		}
		fi, err := d.Info()
		if err == nil {
			size += fi.Size()
		}
		return err
	})
	return size, err
}

func extract(root *os.Root, name string, f *os.File, size int64, limits UnpackLimits) (int64, error) {
	x := extractor{root: root, remaining: limits}
	var err error
	switch {
	case strings.HasSuffix(name, ".zip"):
		err = x.unzip(f, size)
	case strings.HasSuffix(name, ".tar"):
		err = x.untar(io.NewSectionReader(f, 0, size))
	default:
		var g *gzip.Reader
		g, err = gzip.NewReader(io.NewSectionReader(f, 0, size))
		if err == nil {
			err = x.untar(g)
			if err == nil {
				// Read through gzip's checksum, bounding trailing padding.
				n, e := io.Copy(io.Discard, io.LimitReader(g, 1<<20))
				if e != nil || n == 1<<20 {
					err = errors.New("invalid gzip trailer")
				}
			}
			err = errors.Join(err, g.Close())
		}
	}
	if err != nil {
		return 0, err
	}
	return x.seal()
}
