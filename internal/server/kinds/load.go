package kinds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/proto"
	"github.com/pelletier/go-toml/v2"
)

func (r *Registry) Lookup(kind string) (Manifest, bool) { m, ok := r.entries[kind]; return m, ok }

func (r *Registry) Load(dirs []string, python bool, url string) error {
	if python {
		if url == "" {
			return errors.New("py.run requires server.internal_url")
		}
		if err := r.Register(pyRun()); err != nil {
			return err
		}
	}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || d.Name() != "manifest.toml" && d.Name() != "manifest.json" {
				return nil
			}
			m, err := readManifest(path)
			if err == nil && m.GrantTaskToken && url == "" {
				err = errors.New("grant_task_token requires server.internal_url")
			}
			if err == nil {
				err = r.Register(m)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func readManifest(path string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if filepath.Ext(path) == ".toml" {
		var obj map[string]any
		if err = toml.Unmarshal(b, &obj); err != nil {
			return m, err
		}
		if b, err = json.Marshal(obj); err != nil {
			return m, err
		}
	}
	b, err = proto.Canonicalize(b)
	if err != nil {
		return m, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(b, &fields); err != nil {
		return m, err
	}
	for key, v := range fields {
		if key != strings.ToLower(key) || string(v) == "null" {
			return m, fmt.Errorf("invalid manifest field %s", key)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	raw := struct {
		*Manifest
		Env map[string]*string `json:"env"`
	}{Manifest: &m}
	if err = dec.Decode(&raw); err != nil {
		return m, err
	}
	if raw.Env != nil {
		m.Env = make(map[string]string, len(raw.Env))
		for k, v := range raw.Env {
			if k == "" || strings.HasPrefix(k, "SEANCER_") || strings.ContainsAny(k, "=\x00") || v == nil || strings.ContainsRune(*v, 0) {
				return m, errors.New("invalid manifest env")
			}
			m.Env[k] = *v
		}
	}
	if m.Kind.Kind == "py.run" || len(m.Exec) == 0 || strings.TrimSpace(m.Exec[0]) == "" ||
		m.Version != nil && strings.TrimSpace(*m.Version) == "" {
		return m, errors.New("invalid external kind, version or exec")
	}
	for _, v := range m.Exec {
		if strings.ContainsRune(v, 0) {
			return m, errors.New("invalid exec argument")
		}
	}
	for i, v := range m.Licenses {
		if strings.TrimSpace(v) == "" || slices.Contains(m.Licenses[:i], v) {
			return m, errors.New("invalid license")
		}
	}
	for i, v := range m.RequiredResources {
		if strings.TrimSpace(v.Type) == "" || strings.TrimSpace(v.Name) == "" || strings.TrimSpace(v.Version) == "" || slices.Contains(m.RequiredResources[:i], v) {
			return m, errors.New("invalid required resource")
		}
	}
	m.AdapterDir, err = filepath.Abs(filepath.Dir(path))
	if err != nil {
		return m, err
	}
	for _, key := range m.RequiredInputs {
		if _, ok := m.Inputs[key]; !ok {
			return m, errors.New("unknown required input")
		}
	}
	var schema struct {
		Additional *bool                      `json:"additionalProperties"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if len(m.Params) > 0 && m.Params[0] == '{' {
		if err = json.Unmarshal(m.Params, &schema); err != nil {
			return m, err
		}
	}
	types := make(map[string]string, len(schema.Properties))
	for key, prop := range schema.Properties {
		var def struct{ Type string }
		if json.Unmarshal(prop, &def) == nil {
			types[key] = def.Type
		}
	}
	m.Validate = func(req proto.TaskRequest, quote bool) *proto.RequestError {
		for _, key := range m.RequiredInputs {
			if _, ok := req.Inputs[key]; !ok && !quote {
				return bad("missing input " + key)
			}
		}
		var params map[string]any
		if len(req.Params) > 0 && (json.Unmarshal(req.Params, &params) != nil || params == nil) {
			return bad("params must be an object")
		}
		for _, key := range schema.Required {
			if _, ok := params[key]; !ok {
				return bad("missing parameter " + key)
			}
		}
		for key, value := range params {
			_, known := schema.Properties[key]
			if !known && schema.Additional != nil && !*schema.Additional {
				return bad("unknown parameter " + key)
			}
			if !matchesType(types[key], value) {
				return bad("invalid parameter " + key)
			}
		}
		return nil
	}
	return m, nil
}

func matchesType(kind string, value any) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "integer", "number":
		n, ok := value.(float64)
		return ok && (kind == "number" || math.Trunc(n) == n)
	}
	return true
}

func bad(msg string) *proto.RequestError {
	return &proto.RequestError{Code: proto.BadRequest, Message: msg}
}

func pyRun() Manifest {
	v := "1"
	return Manifest{GrantTaskToken: true, RequiresSandbox: true, Validate: validatePython, Kind: proto.Kind{
		Kind: "py.run", Version: &v, Title: "Run Python", Description: "Supply code or a script input key. args are passed as argv. Write optional verdict, summary and relative outputs to result.json. Use a small service for coordination.",
		Modes:            []proto.Mode{proto.Call, proto.Batch, proto.Service},
		DefaultResources: &proto.Resources{CPU: 1, MemoryMB: 512, MaxRuntimeS: 60},
		Params:           json.RawMessage(`{"type":"object","additionalProperties":false,"oneOf":[{"required":["code"]},{"required":["script"]}],"properties":{"code":{"type":"string"},"script":{"type":"string","minLength":1},"args":{"type":"array","items":{"type":"string"}},"python":{"type":"string","minLength":1,"default":"python3"}}}`),
	}}
}

func validatePython(req proto.TaskRequest, quote bool) *proto.RequestError {
	var p map[string]any
	if json.Unmarshal(req.Params, &p) != nil || (p["code"] == nil) == (p["script"] == nil) {
		return bad("supply exactly one of code or script")
	}
	for k, v := range p {
		switch k {
		case "python", "code", "script":
			s, ok := v.(string)
			if !ok || strings.ContainsRune(s, 0) || k != "code" && s == "" {
				return bad("invalid " + k)
			}
			if k == "script" && !quote {
				if _, ok := req.Inputs[s]; !ok {
					return bad("script must name an input")
				}
			}
		case "args":
			args, ok := v.([]any)
			if !ok {
				return bad("args must be a string array")
			}
			for _, a := range args {
				s, ok := a.(string)
				if !ok || strings.ContainsRune(s, 0) {
					return bad("invalid argument")
				}
			}
		default:
			return bad("unknown parameter " + k)
		}
	}
	return nil
}
