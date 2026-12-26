package pack

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/many-question/seancer/internal/client/config"
)

type References struct {
	Kept      []string  `json:"kept,omitempty"`
	Rewritten []Rewrite `json:"rewritten,omitempty"`
}

type Rewrite struct {
	File string `json:"file"`
	From string `json:"from"`
	To   string `json:"to"`
}

const spice = ".include .inc .lib .hdl"

var directives = map[string]string{
	".scs": "include ahdl_include",
	".sp":  spice,
	".cir": spice,
	".spi": spice,
	".cdl": ".include",
}

func netlist(name string) bool { return directives[strings.ToLower(filepath.Ext(name))] != "" }

type reference struct {
	start, end  int
	raw, target string
}

var (
	language    = regexp.MustCompile(`(?im)^[ \t]*simulator[ \t]+lang[ \t]*=[ \t]*(spice|spectre)\b[^\n]*`)
	spectreJoin = regexp.MustCompile(`\\[ \t]*\r?\n`)
	spiceJoin   = regexp.MustCompile(`\r?\n[ \t]*\+`)
	directive   = regexp.MustCompile(`(?im)^[ \t]*(include|ahdl_include|\.include|\.inc|\.lib|\.hdl)[ \t]+("[^"\r\n]*"|'[^'\r\n]*'|[^ \t\r\n]+)([^\r\n]*)`)
)

func unresolved(file, ref string) error {
	return fmt.Errorf("%s: cannot resolve include %q; explicitly pack the directory or archive before submitting", file, ref)
}

func scan(name, body string) ([]reference, error) {
	ext := strings.ToLower(filepath.Ext(name))
	if directives[ext] == "" {
		return nil, nil
	}
	// Language switches delimit sections with different continuation and comment rules.
	var refs []reference
	start := 0
	ops := directives[ext]
	if ext == ".scs" {
		for _, m := range language.FindAllStringSubmatchIndex(body, -1) {
			var err error
			refs, err = scanSection(name, body[start:m[0]], ops, start, refs)
			if err != nil {
				return nil, err
			}
			start = m[1]
			ops = directives[ext]
			if strings.EqualFold(body[m[2]:m[3]], "spice") {
				ops = spice
			}
		}
	}
	return scanSection(name, body[start:], ops, start, refs)
}

func scanSection(name, body, ops string, offset int, refs []reference) ([]reference, error) {
	spectre := ops == directives[".scs"]
	join := spiceJoin
	if spectre {
		join = spectreJoin
	}
	// Preserve byte positions so only path tokens change in the archived copy.
	lines := join.ReplaceAllStringFunc(body, func(s string) string { return strings.Repeat(" ", len(s)) })
	for _, m := range directive.FindAllStringSubmatchIndex(lines, -1) {
		op := strings.ToLower(lines[m[2]:m[3]])
		if !strings.Contains(" "+ops+" ", " "+op+" ") {
			continue
		}
		a, b := m[4], m[5]
		rest := strings.TrimSpace(lines[m[6]:m[7]])
		raw := lines[a:b]
		quoted := raw[0] == '"' || raw[0] == '\''
		if quoted {
			if len(raw) < 2 || raw[len(raw)-1] != raw[0] {
				return nil, unresolved(name, raw)
			}
			a++
			b--
			raw = lines[a:b]
		}
		if spectre {
			if !quoted {
				if i := strings.Index(raw, "//"); i > 0 {
					raw = raw[:i]
					b = a + i
					rest = ""
				}
			}
			if strings.HasPrefix(rest, "//") {
				rest = ""
			}
		} else if strings.HasPrefix(rest, "$") {
			rest = ""
		}
		if raw == "" || strings.HasPrefix(raw, "~") || strings.ContainsAny(raw, "$%{}()`\"'") ||
			(!quoted && strings.Contains(raw, "+")) || (rest != "" && strings.ContainsAny(rest[:1], "+$%{`\"'")) {
			return nil, unresolved(name, raw)
		}
		// A bare .lib section opens a model block, not another file.
		if op == ".lib" && rest == "" && !quoted && !strings.ContainsAny(raw, "./\\") {
			continue
		}
		refs = append(refs, reference{start: offset + a, end: offset + b, raw: raw})
	}
	return refs, nil
}

// Compare server paths independently of the local OS.
func portable(s string) string {
	s = strings.ReplaceAll(s, "\\", "/")
	if len(s) >= 3 && s[1:3] == ":/" {
		return strings.ToLower(s[:2] + path.Clean(s[2:]))
	}
	if strings.HasPrefix(s, "//") {
		return "/" + strings.ToLower(path.Clean(s))
	}
	return path.Clean(s)
}

func external(name string, roots []string) bool {
	for _, root := range roots {
		p := portable(root)
		if name == p || strings.HasPrefix(name, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}

type source struct {
	body string
	refs []reference
}

// A Windows drive or UNC share has its own common ancestor. Only add
// volume directories when an absolute copy crosses a volume boundary.
func archivePaths(names []string) (map[string]string, error) {
	type volume struct {
		root, prefix string
		rules        ignoreRules
	}
	volumes := map[string]*volume{}
	for _, name := range names {
		drive := strings.ToLower(filepath.VolumeName(name))
		v := volumes[drive]
		if v == nil {
			v = &volume{root: filepath.Dir(name), prefix: fmt.Sprintf("volume%d", len(volumes))}
			volumes[drive] = v
		}
		for {
			rel, err := filepath.Rel(v.root, name)
			if err != nil {
				return nil, err
			}
			if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				break
			}
			v.root = filepath.Dir(v.root)
		}
	}
	for _, v := range volumes {
		rules, err := readIgnore(v.root)
		if err != nil {
			return nil, err
		}
		v.rules = rules
	}
	keys := map[string]string{}
	for _, name := range names {
		v := volumes[strings.ToLower(filepath.VolumeName(name))]
		rel, err := filepath.Rel(v.root, name)
		if err != nil {
			return nil, err
		}
		key := filepath.ToSlash(rel)
		if !valid(key) {
			return nil, unresolved(name, key)
		}
		for part := key; part != "."; part = path.Dir(part) {
			skip, e := v.rules.ignored(part, part != key)
			if e != nil {
				return nil, e
			}
			if skip {
				return nil, fmt.Errorf("%s excluded by .seancerignore", key)
			}
		}
		if len(volumes) > 1 {
			key = path.Join(v.prefix, key)
		}
		keys[name] = key
	}
	return keys, nil
}

func bundle(ctx context.Context, f File, policy config.Pack) (File, error) {
	var sources []string
	files := map[string]source{}
	queue := []string{f.Source}
	var absolute []string
	bundled := false
	// Drain the relative graph first so absolute dependencies cannot move its root.
	projectCount := 0
	for len(queue) > 0 || len(absolute) > 0 {
		externalCopy := len(queue) == 0
		var name string
		if externalCopy {
			name, absolute = absolute[0], absolute[1:]
		} else {
			name, queue = queue[0], queue[1:]
		}
		if err := ctx.Err(); err != nil {
			return File{}, err
		}
		if _, ok := files[name]; ok {
			continue
		}
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return File{}, unresolved(f.Source, name)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return File{}, err
		}
		body := string(data)
		refs, err := scan(name, body)
		if err != nil {
			return File{}, err
		}
		files[name] = source{body, refs}
		sources = append(sources, name)
		if !externalCopy {
			projectCount++
		}
		for j := range refs {
			ref := &refs[j]
			p := portable(ref.raw)
			target := filepath.FromSlash(strings.ReplaceAll(ref.raw, "\\", "/"))
			absoluteRef := path.IsAbs(p) || len(p) >= 3 && p[1:3] == ":/"
			if absoluteRef {
				if external(p, policy.ExternalPaths) {
					f.Kept = append(f.Kept, ref.raw)
					continue
				}
				if policy.AbsolutePaths != "copy" {
					return File{}, fmt.Errorf("%s: absolute include %q is forbidden", name, ref.raw)
				}
				if !filepath.IsAbs(target) {
					return File{}, unresolved(name, ref.raw)
				}
				target = filepath.Clean(target)
			} else {
				target = filepath.Join(filepath.Dir(name), target)
			}
			bundled = true
			if externalCopy || absoluteRef {
				ref.target = target
				absolute = append(absolute, target)
			} else {
				queue = append(queue, target)
			}
		}
	}
	if !bundled {
		return f, nil
	}
	keys, err := archivePaths(sources[:projectCount])
	if err != nil {
		return File{}, err
	}
	copies, err := archivePaths(sources[projectCount:])
	if err != nil {
		return File{}, err
	}
	for name, key := range copies {
		keys[name] = path.Join("_abs", key)
	}
	f.Entry = keys[f.Source]
	staged := map[string]string{}
	var names []string
	for _, name := range sources {
		key := keys[name]
		if _, exists := staged[key]; exists {
			return File{}, fmt.Errorf("archive path conflict: %s", key)
		}
		src := files[name]
		var out strings.Builder
		last := 0
		for _, ref := range src.refs {
			if ref.target == "" {
				continue
			}
			to, e := filepath.Rel(filepath.Dir(key), keys[ref.target])
			if e != nil {
				return File{}, e
			}
			to = filepath.ToSlash(to)
			if to == ref.raw {
				continue
			}
			out.WriteString(src.body[last:ref.start])
			out.WriteString(to)
			last = ref.end
			f.Rewritten = append(f.Rewritten, Rewrite{key, ref.raw, to})
		}
		if last == 0 {
			staged[key] = src.body
		} else {
			out.WriteString(src.body[last:])
			staged[key] = out.String()
		}
		names = append(names, key)
	}
	f.Name = strings.TrimSuffix(f.Name, filepath.Ext(f.Name)) + ".tar"
	return stage(f, func(w io.Writer) error { return writeTar(ctx, w, "", names, staged) })
}
