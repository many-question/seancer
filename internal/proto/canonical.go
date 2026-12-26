package proto

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Canonicalize applies RFC 8785 to v1's lossless subset of JSON numbers.
// Always pass the original request, before defaults, ID rewrites or struct decoding.
func Canonicalize(raw []byte) ([]byte, error) {
	v, err := parseJSON(raw)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	writeCanonical(&out, v)
	return out.Bytes(), nil
}

func PayloadSHA256(raw []byte) ([sha256.Size]byte, error) {
	b, err := Canonicalize(raw)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(b), nil
}

// decimalParts returns a nonzero decimal's signed significand and base-10
// exponent. Compare decimal values, not binary fractions (0.9 is valid).
func decimalParts(s string) (string, int) {
	mantissa, exp, _ := strings.Cut(strings.ToLower(s), "e")
	// For a finite nonzero float the exponent is bounded by the token length
	// plus the binary64 decimal range. No exponent-sized allocation is needed.
	power, _ := strconv.Atoi(exp)
	sign := ""
	if strings.HasPrefix(mantissa, "-") {
		sign = "-"
		mantissa = mantissa[1:]
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	trimmed := strings.TrimRight(digits, "0")
	return sign + trimmed, power - len(frac) + len(digits) - len(trimmed)
}

func canonicalNumber(n json.Number) (json.Number, error) {
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.Abs(f) > 1<<53-1 {
		return "", fmt.Errorf("unsafe JSON number, use a string for large or precise values")
	}
	if f == 0 {
		mantissa, _, _ := strings.Cut(strings.ToLower(n.String()), "e")
		if strings.Trim(mantissa, "-0.") != "" {
			return "", fmt.Errorf("JSON number underflows, use a string")
		}
		return "0", nil
	}
	// encoding/json formats finite float64 values with ECMAScript's shortest
	// decimal and exponent cutoffs, including the leading + for large exponents.
	b, _ := json.Marshal(f)
	a, p := decimalParts(n.String())
	c, q := decimalParts(string(b))
	if a != c || p != q {
		return "", fmt.Errorf("JSON number loses precision, use a string")
	}
	return json.Number(b), nil
}

func writeCanonical(out *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(x))
	case json.Number:
		out.WriteString(x.String())
	case string:
		writeString(out, x)
	case []any:
		out.WriteByte('[')
		for i, item := range x {
			if i != 0 {
				out.WriteByte(',')
			}
			writeCanonical(out, item)
		}
		out.WriteByte(']')
	case map[string]any:
		type key struct {
			name  string
			units []uint16
		}
		keys := make([]key, 0, len(x))
		for k := range x {
			keys = append(keys, key{k, utf16.Encode([]rune(k))})
		}
		slices.SortFunc(keys, func(a, b key) int { return slices.Compare(a.units, b.units) })
		out.WriteByte('{')
		for i, k := range keys {
			if i != 0 {
				out.WriteByte(',')
			}
			writeString(out, k.name)
			out.WriteByte(':')
			writeCanonical(out, x[k.name])
		}
		out.WriteByte('}')
	}
}

// JCS escapes control characters, quotes and backslashes only. In particular,
// HTML metacharacters and U+2028/U+2029 must remain literal UTF-8.
func writeString(out *bytes.Buffer, s string) {
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\t':
			out.WriteString(`\t`)
		case '\n':
			out.WriteString(`\n`)
		case '\f':
			out.WriteString(`\f`)
		case '\r':
			out.WriteString(`\r`)
		default:
			if r < 0x20 {
				fmt.Fprintf(out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}
