package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type line struct {
	indent int
	body   string
}

func parseFile(raw []byte) (object, error) {
	s := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
	if strings.HasPrefix(s, "{") {
		v, err := value(s)
		if err != nil {
			return nil, err
		}
		m, ok := v.(object)
		if !ok {
			return nil, fmt.Errorf("expected mapping")
		}
		return m, nil
	}
	var lines []line
	for _, row := range strings.Split(s, "\n") {
		row, _, _ = split(row, '#')
		body := strings.TrimSpace(row)
		if body == "" || body == "---" {
			continue
		}
		indent := len(row) - len(strings.TrimLeft(row, " "))
		if row[indent] == '\t' {
			return nil, fmt.Errorf("tab indentation")
		}
		lines = append(lines, line{indent, body})
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty task file")
	}
	v, rest, err := block(lines)
	if err != nil {
		return nil, err
	}
	m, ok := v.(object)
	if len(rest) > 0 || !ok {
		return nil, fmt.Errorf("invalid task mapping or indentation")
	}
	return m, nil
}

// Split only outside quotes and nested flow collections.
func split(s string, sep byte) (string, string, bool) {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == sep && (depth == 0 || sep == '#') && (sep != '#' || i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i], s[i+1:], true
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
	}
	return s, "", false
}

func key(s string, m object) (string, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "'") || strings.HasPrefix(s, "\"") {
		v, err := value(s)
		if err != nil {
			return "", err
		}
		s, _ = v.(string)
	}
	if _, ok := m[s]; ok || s == "" {
		return "", fmt.Errorf("empty or duplicate key %q", s)
	}
	return s, nil
}

func block(lines []line) (any, []line, error) {
	indent := lines[0].indent
	isList := func(s string) bool { return s == "-" || strings.HasPrefix(s, "- ") }
	list := isList(lines[0].body)
	m := object{}
	items := []any{}
	for len(lines) > 0 && lines[0].indent == indent {
		row := lines[0].body
		lines = lines[1:]
		var k string
		var err error
		if list != isList(row) {
			return nil, nil, fmt.Errorf("mixed mapping and list")
		}
		if list {
			row = row[1:]
		} else {
			name, tail, ok := split(row, ':')
			if !ok {
				return nil, nil, fmt.Errorf("expected mapping: %s", row)
			}
			k, err = key(name, m)
			if err != nil {
				return nil, nil, err
			}
			row = tail
		}
		var v any
		if strings.TrimSpace(row) != "" {
			v, err = value(row)
		} else if len(lines) > 0 && lines[0].indent > indent {
			v, lines, err = block(lines)
		}
		if err != nil {
			return nil, nil, err
		}
		if list {
			items = append(items, v)
		} else {
			m[k] = v
		}
	}
	if list {
		return items, lines, nil
	}
	return m, lines, nil
}

func scalar(s string) any {
	var v any
	if json.Valid([]byte(s)) {
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		if d.Decode(&v) == nil {
			return v
		}
	}
	return s
}

func value(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty value")
	}
	switch s[0] {
	case '"':
		return strconv.Unquote(s)
	case '\'':
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return nil, fmt.Errorf("unterminated string")
		}
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	case '{', '[':
		if json.Valid([]byte(s)) {
			return scalar(s), nil
		}
		mapping := s[0] == '{'
		if mapping && !strings.HasSuffix(s, "}") || !mapping && !strings.HasSuffix(s, "]") {
			return nil, fmt.Errorf("unterminated collection")
		}
		rest := strings.TrimSpace(s[1 : len(s)-1])
		m := object{}
		items := []any{}
		for rest != "" {
			part, tail, _ := split(rest, ',')
			rest = strings.TrimSpace(tail)
			var k string
			var err error
			if mapping {
				name, v, ok := split(part, ':')
				if !ok {
					return nil, fmt.Errorf("expected key: value")
				}
				k, err = key(name, m)
				if err != nil {
					return nil, err
				}
				part = v
			}
			v, err := value(part)
			if err != nil {
				return nil, err
			}
			if mapping {
				m[k] = v
			} else {
				items = append(items, v)
			}
		}
		if mapping {
			return m, nil
		}
		return items, nil
	}
	return scalar(s), nil
}
