package kinds

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/proto"
)

func (r *Registry) Validate(req proto.TaskRequest, host []proto.HostResource, quote bool) (*string, *proto.RequestError) {
	m, ok := r.entries[req.Kind]
	unsupported := func(msg string) (*string, *proto.RequestError) {
		return nil, &proto.RequestError{Code: proto.Unsupported, Message: msg}
	}
	if !ok {
		return unsupported("unknown kind " + req.Kind)
	}
	if !slices.Contains(m.Modes, req.Mode) {
		return unsupported("kind does not support " + string(req.Mode))
	}
	if req.KindVersion != nil && (m.Version == nil || *m.Version != *req.KindVersion) {
		return unsupported("kind_version unavailable")
	}
	for _, need := range m.RequiredResources {
		if !slices.Contains(host, need) {
			return unsupported(fmt.Sprintf("missing %s %s@%s", need.Type, need.Name, need.Version))
		}
	}
	for key := range req.Inputs {
		_, known := m.Inputs[key]
		if key == "" || len(key) > 255 || strings.ContainsRune(key, 0) || strings.ContainsAny(key, "/\\") || key == "." || key == ".." || m.Inputs != nil && !known {
			return nil, &proto.RequestError{Code: proto.BadRequest, Message: "invalid input key " + key}
		}
	}
	if m.Validate != nil {
		return m.Version, m.Validate(req, quote)
	}
	return m.Version, nil
}
func validateEcho(req proto.TaskRequest, _ bool) *proto.RequestError {
	if len(req.Params) == 0 {
		return nil
	}
	bad := func(name string) *proto.RequestError {
		return &proto.RequestError{Code: proto.BadRequest, Message: "invalid echo " + name}
	}
	var p map[string]json.RawMessage
	if json.Unmarshal(req.Params, &p) != nil || p == nil {
		return bad("params object")
	}
	for k, b := range p {
		switch k {
		case "summary":
			if encoded, err := json.Marshal(b); err != nil || len(encoded) > proto.MaxSummaryBytes {
				return bad("summary exceeds 64 KiB")
			}
		case "sleep_s":
			var n *float64
			if json.Unmarshal(b, &n) != nil || n == nil || *n < 0 {
				return bad(k)
			}
		case "write_bytes":
			var n *int64
			if json.Unmarshal(b, &n) != nil || n == nil || *n < 0 {
				return bad(k)
			}
		case "verdict":
			var v proto.Verdict
			if json.Unmarshal(b, &v) != nil || v != proto.Pass && v != proto.Fail && v != proto.None {
				return bad(k)
			}
		case "fail":
			if string(b) == "null" {
				continue
			}
			var fields map[string]json.RawMessage
			var f proto.TaskError
			if json.Unmarshal(b, &fields) != nil || fields["code"] == nil || string(fields["message"]) == "null" || string(fields["retryable"]) == "null" || json.Unmarshal(b, &f) != nil || f.Code == "" {
				return bad(k)
			}
		default:
			// encoding/json folds field names when decoding the worker's arguments.
			// Do not allow an alias to bypass validation of a known parameter.
			switch strings.ToLower(k) {
			case "summary", "sleep_s", "write_bytes", "fail", "verdict":
				return bad(k)
			}
		}
	}
	return nil
}
