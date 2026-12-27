package pack

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func List(ctx context.Context, c *api.Client, dir string) ([]proto.File, error) {
	req := proto.ListFilesRequest{Dir: dir}
	var out []proto.File
	for {
		page, err := c.ListFiles(ctx, req)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if !page.Truncated {
			return out, nil
		}
		if len(page.Items) == 0 || out[len(out)-1].Path <= req.After {
			return nil, errors.New("invalid file cursor")
		}
		req.After = out[len(out)-1].Path
	}
}

func Lookup(ctx context.Context, c *api.Client, r Ref) (proto.File, error) {
	dir := ""
	if r.TaskID != "" {
		dir = strings.SplitN(r.Path, "/", 3)[0] + "/" + r.TaskID
	}
	files, err := List(ctx, c, dir)
	if err != nil {
		return proto.File{}, err
	}
	for _, f := range files {
		if f.Path == r.Path {
			return f, nil
		}
	}
	return proto.File{}, fmt.Errorf("%s:%s: file missing", r.Server, r.Path)
}

// Transfer is scoped to one task. The caller classifies dependencies
// before requesting a copy. Never read more than the advertised size + 1.
type Transfer struct {
	Allowed   bool
	Remaining int64
}

func (t *Transfer) Copy(ctx context.Context, c *api.Client, src proto.File, static bool) (File, error) {
	if !static || !t.Allowed || src.SizeBytes < 0 || src.SizeBytes > t.Remaining {
		return File{}, errors.New("transfer forbidden or exceeds max_transfer")
	}
	t.Remaining -= src.SizeBytes
	f := File{Source: src.Path, Name: path.Base(src.Path), Size: src.SizeBytes, SHA256: src.SHA256, remote: c}
	if f.SHA256 == "" {
		return f.download(ctx)
	}
	return f, nil
}

func (f File) download(ctx context.Context) (File, error) {
	d, err := f.remote.GetFile(ctx, proto.GetFileRequest{Path: f.Source})
	if err != nil {
		return File{}, err
	}
	defer d.Body.Close()
	tmp, err := stage(f, func(w io.Writer) error { _, err := io.Copy(w, io.LimitReader(d.Body, f.Size+1)); return err })
	if err != nil {
		return File{}, err
	}
	if tmp.Size != f.Size || f.SHA256 != "" && tmp.SHA256 != f.SHA256 {
		tmp.Close()
		return File{}, errors.New("remote content changed")
	}
	return tmp, nil
}

type Item struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size_bytes"`
	Skip   bool   `json:"skip"`
	References
	file File
}

type UploadPlan struct {
	Items    []Item `json:"items"`
	Bytes    int64  `json:"upload_bytes"`
	existing []proto.File
}

func Plan(ctx context.Context, c *api.Client) (UploadPlan, error) {
	files, err := List(ctx, c, "")
	return UploadPlan{existing: files}, err
}

// WithSuffix keeps compressed tar archives recognizable after renaming.
func WithSuffix(name, suffix string) string {
	ext := path.Ext(name)
	switch strings.ToLower(ext) {
	case ".gz", ".bz2", ".xz", ".zst":
		if strings.HasSuffix(strings.ToLower(strings.TrimSuffix(name, ext)), ".tar") {
			ext = name[len(name)-len(ext)-4:]
		}
	}
	return strings.TrimSuffix(name, ext) + "-" + suffix + ext
}

// Clone isolates speculative filename allocation from the selected plan.
func (p UploadPlan) Clone() UploadPlan {
	p.Items = slices.Clone(p.Items)
	p.existing = slices.Clone(p.existing)
	return p
}

func (p *UploadPlan) Add(f File) (string, error) {
	if b, err := hex.DecodeString(f.SHA256); err != nil || len(b) != 32 {
		return "", errors.New("invalid sha256")
	}
	for _, v := range p.Items {
		if v.SHA256 == f.SHA256 {
			return v.Name, nil
		}
	}
	for _, n := range []int{8, 16} {
		name := WithSuffix(f.Name, f.SHA256[:n])
		collision, skip := false, false
		for _, v := range p.existing {
			if v.SHA256 == f.SHA256 {
				name, skip = v.Path, true
				break
			}
			if v.Path == name {
				collision = true
			}
		}
		if collision && !skip {
			continue
		}
		p.Items = append(p.Items, Item{f.Source, name, f.SHA256, f.Size, skip, f.References, f})
		if !skip {
			p.Bytes += f.Size
			p.existing = append(p.existing, proto.File{Path: name, SHA256: f.SHA256})
		}
		return name, nil
	}
	return "", fmt.Errorf("hash name collision for %s", f.Name)
}

func (p UploadPlan) Upload(ctx context.Context, c *api.Client, db *state.Store, info proto.Info) error {
	for _, v := range p.Items {
		if v.Skip {
			// Reusing another client's upload does not confer GC ownership.
			if err := db.UseUpload(ctx, info.InstanceID, info.User, v.Name, v.SHA256); err != nil {
				return err
			}
			continue
		}
		if err := v.put(ctx, c); err != nil {
			return err
		}
		if err := db.TouchUpload(ctx, info.InstanceID, info.User, v.Name, v.SHA256, v.Size); err != nil {
			return err
		}
	}
	return nil
}

func (v Item) put(ctx context.Context, c *api.Client) error {
	f := v.file
	if f.local == "" {
		tmp, err := f.download(ctx)
		if err != nil {
			return err
		}
		defer tmp.Close()
		f = tmp
	}
	in, err := os.Open(f.local)
	if err != nil {
		return err
	}
	defer in.Close()
	got, _, err := c.PutFile(ctx, proto.PutFileRequest{Name: v.Name, Body: in})
	if err != nil {
		return err
	}
	if got.SHA256 != v.SHA256 || got.SizeBytes != v.Size || got.Path != v.Name {
		return fmt.Errorf("upload mismatch: %s", v.Name)
	}
	return nil
}
