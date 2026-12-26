package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// DecodeRequest checks JSON and the wire shape of a v1 request. Resource
// limits, kind-specific parameters and state-dependent checks belong to M1.
func DecodeRequest(raw []byte, dst any) error {
	if len(raw) > MaxRequestBytes {
		return errors.New("request exceeds 1 MiB")
	}
	v, err := parseJSON(raw)
	if err != nil {
		return err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return errors.New("expected JSON object")
	}
	switch out := dst.(type) {
	case *TaskRequest:
		var r TaskRequest
		if err := decodeObject(raw, obj, &r, &r.Extensions); err != nil {
			return err
		}
		if err := validateTask(r, obj, false); err != nil {
			return err
		}
		*out = r
	case *QuoteRequest:
		var r QuoteRequest
		if err := decodeObject(raw, obj, &r, &r.Extensions); err != nil {
			return err
		}
		if _, present := obj["count"]; present && (r.Count == nil || *r.Count < 1) {
			return errors.New("count must be positive")
		}
		if err := validateTask(r.TaskRequest, obj, false); err != nil {
			return err
		}
		*out = r
	case *BatchTaskRequest:
		var r BatchTaskRequest
		if err := checkFields(obj, &r, &r.Extensions); err != nil {
			return err
		}
		// Decode children separately to preserve error.task even for type errors.
		var envelope struct {
			RequestID string                     `json:"request_id"`
			Tasks     map[string]json.RawMessage `json:"tasks"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return err
		}
		if len(envelope.Tasks) == 0 {
			return errors.New("tasks must be nonempty")
		}
		r.RequestID = envelope.RequestID
		r.Tasks = make(map[string]TaskRequest, len(envelope.Tasks))
		children := obj["tasks"].(map[string]any)
		for name, data := range envelope.Tasks {
			var child TaskRequest
			if name == "" || strings.Contains(name, "/") || strings.HasPrefix(name, "@") {
				return &BatchChildError{name, fmt.Errorf("invalid batch task name %q", name)}
			}
			fields, ok := children[name].(map[string]any)
			if !ok {
				return &BatchChildError{name, errors.New("task must be an object")}
			}
			if err := decodeObject(data, fields, &child, &child.Extensions); err != nil {
				return &BatchChildError{name, err}
			}
			if err := validateTask(child, fields, true); err != nil {
				return &BatchChildError{name, err}
			}
			r.Tasks[name] = child
		}
		*out = r
	case *PurgeRequest:
		var r PurgeRequest
		if err := decodeObject(raw, obj, &r, &r.Extensions); err != nil {
			return err
		}
		if obj["cancel"] == nil || r.Delete == nil {
			return errors.New("purge requires cancel and delete")
		}
		if labels, ok := obj["labels"].(map[string]any); ok {
			for _, v := range labels {
				if v == nil {
					return errors.New("labels must be strings")
				}
			}
		}
		if r.Labels != nil && slices.Contains(r.Delete, "data") {
			return errors.New("labels must be an object and cannot accompany data deletion")
		}
		for _, target := range r.Delete {
			if target != "outputs" && target != "tasks" && target != "data" {
				return fmt.Errorf("invalid delete target %q", target)
			}
		}
		*out = r
	case *PublishEventRequest:
		var r PublishEventRequest
		if err := decodeObject(raw, obj, &r, &r.Extensions); err != nil {
			return err
		}
		if !strings.HasPrefix(r.Type, "x.") || len(r.Data) == 0 || len(r.Data) > MaxEventDataBytes {
			return errors.New("expected x.* event with data up to 64 KiB")
		}
		*out = r
	default:
		return fmt.Errorf("unsupported request type %T", dst)
	}
	return nil
}

// SubmissionID checks the envelope before the idempotency gate. The caller
// hashes the original payload and runs DecodeRequest only on a miss.
func SubmissionID(raw []byte) (string, error) {
	id, _, err := BatchEnvelope(raw)
	return id, err
}

// BatchEnvelope returns the size before child decoding so a batch-wide
// limit takes precedence over validation of individual tasks on a miss.
func BatchEnvelope(raw []byte) (string, int, error) {
	if len(raw) > MaxRequestBytes {
		return "", 0, errors.New("request exceeds 1 MiB")
	}
	v, err := parseJSON(raw)
	if err != nil {
		return "", 0, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return "", 0, errors.New("expected JSON object")
	}
	tasks, _ := obj["tasks"].(map[string]any)
	if id, present := obj["request_id"]; present {
		s, ok := id.(string)
		if !ok || s == "" {
			return "", 0, errors.New("request_id must be a nonempty string")
		}
		return s, len(tasks), nil
	}
	return "", len(tasks), nil
}

var ErrMissingKind = errors.New("kind is required")

func validateTask(r TaskRequest, obj map[string]any, child bool) error {
	if r.Kind == "" {
		return ErrMissingKind
	}
	for _, key := range []string{"kind_version", "after", "inputs", "labels", "quote", "request_id"} {
		if v, ok := obj[key]; ok && (v == nil || v == "") {
			return fmt.Errorf("invalid %s", key)
		}
	}
	if labels, ok := obj["labels"].(map[string]any); ok {
		for _, v := range labels {
			if v == nil {
				return errors.New("labels must be strings")
			}
		}
	}
	if r.Resources.CPU < 1 || r.Resources.MemoryMB < 1 || r.Resources.MaxRuntimeS < 1 {
		return errors.New("kind and positive integer resources required")
	}
	if _, given := obj["mode"]; given && r.Mode != Batch && r.Mode != Call && r.Mode != Service {
		return errors.New("invalid mode")
	}
	if _, present := obj["after"]; present && r.Mode != "" && r.Mode != Batch {
		return errors.New("after is batch-only")
	}
	if child {
		if _, present := obj["request_id"]; present || r.Mode != "" && r.Mode != Batch {
			return errors.New("batch children must be batch tasks without request_id")
		}
	}
	return nil
}

func decodeObject(raw []byte, obj map[string]any, dst any, ext *Extensions) error {
	if err := checkFields(obj, dst, ext); err != nil {
		return err
	}
	// Validate fixed nested objects before encoding/json can fold case.
	if resources, ok := obj["resources"].(map[string]any); ok {
		if err := checkFields(resources, &Resources{}, nil); err != nil {
			return err
		}
	}
	if inputs, ok := obj["inputs"].(map[string]any); ok {
		for _, input := range inputs {
			if ref, ok := input.(map[string]any); ok {
				if err := checkFields(ref, &InputRef{}, nil); err != nil {
					return err
				}
			}
		}
	}
	return json.Unmarshal(raw, dst)
}

// Use exact JSON tags, including promoted fields, because encoding/json
// otherwise also accepts case-insensitive matches such as "Kind".
func checkFields(obj map[string]any, dst any, ext *Extensions) error {
	known := map[string]bool{}
	for _, f := range reflect.VisibleFields(reflect.TypeOf(dst).Elem()) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			known[name] = true
		}
	}
	for k, v := range obj {
		if known[k] {
			continue
		}
		if ext == nil || !strings.HasPrefix(k, "x-") {
			return fmt.Errorf("unknown field %q", k)
		}
		if *ext == nil {
			*ext = make(Extensions)
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		(*ext)[k] = b
	}
	return nil
}

// Marshal extensions alongside the known fields, never inside a synthetic
// "extensions" member. Idempotency still hashes the original request bytes.
func withExtensions(v any, ext Extensions) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil || len(ext) == 0 {
		return b, err
	}
	for key := range ext {
		if !strings.HasPrefix(key, "x-") {
			return nil, fmt.Errorf("invalid extension %q", key)
		}
	}
	extra, err := json.Marshal(ext)
	if err != nil {
		return nil, err
	}
	return append(append(b[:len(b)-1], ','), extra[1:]...), nil
}

func (r TaskRequest) MarshalJSON() ([]byte, error) {
	type wire TaskRequest
	return withExtensions(wire(r), r.Extensions)
}

func (r QuoteRequest) MarshalJSON() ([]byte, error) {
	// Avoid promoting TaskRequest.MarshalJSON, which would drop count.
	type task TaskRequest
	return withExtensions(struct {
		task
		Count *int64 `json:"count,omitempty"`
	}{task(r.TaskRequest), r.Count}, r.Extensions)
}

func (r BatchTaskRequest) MarshalJSON() ([]byte, error) {
	type wire BatchTaskRequest
	return withExtensions(wire(r), r.Extensions)
}

func (r PurgeRequest) MarshalJSON() ([]byte, error) {
	type wire PurgeRequest
	return withExtensions(wire(r), r.Extensions)
}

func (r PublishEventRequest) MarshalJSON() ([]byte, error) {
	type wire PublishEventRequest
	return withExtensions(wire(r), r.Extensions)
}
