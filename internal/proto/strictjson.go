package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"
)

const (
	MaxRequestBytes   = MiB
	MaxEventDataBytes = 64 * 1024
	MaxSummaryBytes   = 64 * 1024
)

// DecodeResponse deliberately accepts fields added by newer servers.
func DecodeResponse(raw []byte, dst any) error {
	return json.Unmarshal(raw, dst)
}

// parseJSON consumes one token stream. Object keys are compared after JSON
// unescaping, before a map or Go struct could silently overwrite a value.
func parseJSON(raw []byte) (any, error) {
	if !utf8.Valid(raw) || !validSurrogates(raw) {
		return nil, errors.New("invalid JSON Unicode")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := readValue(d, 0, false)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON content")
	}
	return v, nil
}

func readValue(d *json.Decoder, depth int, tasks bool) (any, error) {
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Number:
		return canonicalNumber(t)
	case json.Delim:
		// Match encoding/json's nesting limit when consuming individual tokens.
		if depth >= 10000 {
			return nil, errors.New("JSON nesting too deep")
		}
		switch t {
		case '{':
			obj := make(map[string]any)
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				key, ok := k.(string)
				if !ok {
					return nil, errors.New("expected JSON object key")
				}
				if _, exists := obj[key]; exists {
					return nil, fmt.Errorf("duplicate JSON key %q", key)
				}
				v, err := readValue(d, depth+1, depth == 0 && key == "tasks")
				if err != nil {
					if tasks {
						return nil, &BatchChildError{key, err}
					}
					return nil, err
				}
				obj[key] = v
			}
			if _, err := d.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			items := make([]any, 0)
			for d.More() {
				v, err := readValue(d, depth+1, false)
				if err != nil {
					return nil, err
				}
				items = append(items, v)
			}
			if _, err := d.Token(); err != nil {
				return nil, err
			}
			return items, nil
		}
		return nil, errors.New("unexpected JSON delimiter")
	default:
		return t, nil
	}
}

// encoding/json replaces unpaired escaped surrogates with U+FFFD. Reject
// them first, while distinguishing literal escaped backslashes from \u.
func validSurrogates(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if i >= len(b) || b[i] != 'u' {
			continue
		}
		if i+5 > len(b) {
			return false
		}
		code, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || i+7 > len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
