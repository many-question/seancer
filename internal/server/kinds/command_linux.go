package kinds

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/many-question/seancer/internal/proto"
)

// External commands receive the workspace as cwd, normalized args.json and
// a JSON input map. Resolve explicit ./wrapper paths relative to the manifest.
func Command(kind, adapter string, argv []string, inputs map[string]string) ([]string, error) {
	if kind != "py.run" {
		if len(argv) == 0 {
			return nil, errors.New("missing adapter command")
		}
		for i, v := range argv {
			if strings.HasPrefix(v, "./") {
				argv[i] = filepath.Join(adapter, v)
			}
		}
		return argv, nil
	}
	var p struct {
		Code           *string
		Script, Python string
		Args           []string
	}
	b, err := os.ReadFile("args.json")
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if p.Python == "" {
		p.Python = "python3"
	}
	argv = []string{p.Python, "-u"}
	if p.Code != nil {
		// Avoid the per-argument execve size limit for inline programs.
		if err = os.WriteFile("program.py", []byte(*p.Code), 0600); err != nil {
			return nil, err
		}
		argv = append(argv, "program.py")
	} else {
		argv = append(argv, inputs[p.Script])
	}
	return append(argv, p.Args...), nil
}

// Called after the worker and its descendants have exited.
func Finalize(dir, kind, id string) (proto.Result, error) {
	r := proto.Result{Verdict: proto.None}
	path := filepath.Join(dir, "result.json")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	invalid := errors.New("invalid result.json")
	if !info.Mode().IsRegular() || info.Size() > proto.MaxRequestBytes {
		return r, invalid
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if !utf8.Valid(b) || !strings.HasPrefix(strings.TrimSpace(string(b)), "{") ||
		json.Unmarshal(b, &r) != nil || r.Error != nil ||
		r.Verdict != proto.None && r.Verdict != proto.Pass && r.Verdict != proto.Fail {
		return r, invalid
	}
	if summary, err := json.Marshal(r.Summary); err != nil || len(summary) > proto.MaxSummaryBytes {
		return r, invalid
	}
	prefix := kind + "/" + id + "/"
	for key, v := range r.Outputs {
		rel := strings.TrimPrefix(v, prefix)
		if !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, "\\\x00") {
			return r, invalid
		}
		path := dir
		for _, part := range strings.Split(rel, "/") {
			path = filepath.Join(path, part)
			info, err := os.Lstat(path)
			if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
				return r, invalid
			}
		}
		r.Outputs[key] = prefix + rel
	}
	return r, nil
}

// A running program can replace its own log. Never follow links or block on a FIFO.
func OpenLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
