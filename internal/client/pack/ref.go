// Package pack resolves client references and prepares content-addressed uploads.
package pack

import (
	"fmt"
	"io/fs"
	"strings"
)

type Ref struct {
	Server, TaskID, Name, Path string
}

func SplitKind(s string) (string, *string, error) {
	k, v, ok := strings.Cut(s, "@")
	if k == "" || ok && (v == "" || strings.Contains(v, "@")) {
		return "", nil, fmt.Errorf("invalid kind %q", s)
	}
	if !ok {
		return k, nil, nil
	}
	return k, &v, nil
}

func valid(s string) bool { return fs.ValidPath(s) && s != "." && !strings.ContainsAny(s, "\\:\x00") }

func Handle(s string) (server, id string, err error) {
	server, id, ok := strings.Cut(s, "/")
	if !ok {
		server, id, ok = strings.Cut(s, ":")
	}
	if !ok || !valid(server) || !strings.HasPrefix(id, "tsk_") || len(id) <= 4 || strings.ContainsAny(id, "/:\\ \t\n") {
		return "", "", fmt.Errorf("invalid handle %q", s)
	}
	return server, id, nil
}

// Parse accepts both server:file and server:data/file. A single letter
// followed by a colon is reserved for Windows drives on every platform.
func Parse(s string) (Ref, error) {
	bad := fmt.Errorf("invalid reference %q", s)
	if s == "" {
		return Ref{}, bad
	}
	if strings.HasPrefix(s, "@") {
		n, p, _ := strings.Cut(s[1:], "/")
		if n == "" || strings.HasPrefix(n, "@") || !valid(p) {
			return Ref{}, bad
		}
		return Ref{Name: n, Path: p}, nil
	}
	server, p, ok := strings.Cut(s, ":")
	if !ok || len(server) < 2 || strings.ContainsAny(server, "/\\") {
		return Ref{Path: s}, nil
	}
	if !valid(p) || strings.ContainsAny(server, " \t\n") {
		return Ref{}, bad
	}
	if strings.HasPrefix(p, "data/") {
		p = p[5:]
		if strings.Contains(p, "/") {
			return Ref{}, bad
		}
	}
	r := Ref{Server: server, Path: p}
	if strings.Contains(p, "/") {
		parts := strings.SplitN(p, "/", 3)
		if len(parts) != 3 || !strings.HasPrefix(parts[1], "tsk_") || len(parts[1]) <= 4 {
			return Ref{}, bad
		}
		r.TaskID = parts[1]
	}
	return r, nil
}
