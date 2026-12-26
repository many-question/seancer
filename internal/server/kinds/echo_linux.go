package kinds

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

// Only public parameters go into the downloadable workspace. Pinned paths
// reach the trusted worker through stdin and never appear in args or logs.
func PrepareWorkspace(dir string, t proto.Task) error {
	b := t.Params
	if len(b) == 0 {
		b = []byte("{}")
	}
	if t.Kind != "echo" {
		normalized, err := proto.Canonicalize(b)
		if err != nil {
			return err
		}
		b = normalized
	}
	if err := os.WriteFile(filepath.Join(dir, "args.json"), b, 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, t.Kind+".log"), nil, 0600)
}

type digest struct {
	Bytes int64  `json:"bytes"`
	SHA   string `json:"sha256"`
}

func hashInput(root string) (digest, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return digest{}, err
	}
	var paths []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return digest{}, err
	}
	slices.Sort(paths)
	h := sha256.New()
	var out digest
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return out, err
		}
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return out, err
		}
		out.Bytes += n
	}
	out.SHA = hex.EncodeToString(h.Sum(nil))
	return out, nil
}

func RunEcho(inputs map[string]string) (proto.Result, error) {
	r := proto.Result{Verdict: proto.None}
	var p struct {
		Sleep   float64          `json:"sleep_s"`
		Fail    *proto.TaskError `json:"fail"`
		Verdict proto.Verdict    `json:"verdict"`
		Summary json.RawMessage  `json:"summary"`
		Write   *int64           `json:"write_bytes"`
	}
	b, err := os.ReadFile("args.json")
	if err != nil {
		return r, err
	}
	if err = json.Unmarshal(b, &p); err != nil {
		return r, err
	}
	log, err := os.OpenFile("echo.log", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return r, err
	}
	defer log.Close()
	if _, err = fmt.Fprintln(log, "echo started"); err != nil {
		return r, err
	}
	start := time.Now()
	for remaining := p.Sleep; remaining > 0; remaining = p.Sleep - time.Since(start).Seconds() {
		time.Sleep(time.Duration(min(remaining, 0.5) * float64(time.Second)))
		if _, err = fmt.Fprintf(log, "echo %.1fs\n", time.Since(start).Seconds()); err != nil {
			return r, err
		}
	}
	if p.Fail != nil {
		r.Error = p.Fail
		return r, nil
	}
	if len(inputs) > 0 {
		sums := map[string]digest{}
		for key, path := range inputs {
			d, err := hashInput(path)
			if err != nil {
				return r, err
			}
			sums[key] = d
		}
		r.Receipt, err = json.Marshal(map[string]any{"inputs_digest": sums})
		if err != nil {
			return r, err
		}
	}
	if p.Write != nil {
		f, err := os.Create("payload.bin")
		if err != nil {
			return r, err
		}
		_, err = io.CopyN(f, zeros{}, *p.Write)
		closeErr := f.Close()
		if err != nil {
			return r, err
		}
		if closeErr != nil {
			return r, closeErr
		}
		r.Outputs = map[string]string{"payload": "echo/" + os.Getenv("SEANCER_TASK_ID") + "/payload.bin"}
	}
	if p.Verdict != "" {
		r.Verdict = p.Verdict
	}
	r.Summary = p.Summary
	return r, nil
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }
