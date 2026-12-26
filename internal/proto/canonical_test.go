package proto

import (
	"crypto/sha256"
	"testing"
)

func TestCanonical(t *testing.T) {
	for raw, want := range map[string]string{
		`{"\ue000":0,"\ud83d\ude00":1,"\r":2,"€":3,"a":{"b":1,"a":2}}`:       `{"\r":2,"a":{"a":2,"b":1},"€":3,"😀":1,"":0}`,
		`[-0,-0.00e2,0.9,1.2e-12,0.00004,1e-6,1e-7,0.0100E+02,true,null,[]]`: `[0,0,0.9,1.2e-12,0.00004,0.000001,1e-7,1,true,null,[]]`,
		`[9007199254740991,-9007199254740991,5e-324]`:                        `[9007199254740991,-9007199254740991,5e-324]`,
		`"\u000f\u0008\t\n\f\r\"\\\/<>&"`:                                    `"\u000f\b\t\n\f\r\"\\/<>&"`,
		`"\u2028\u2029"`:                                                     "\"\u2028\u2029\"",
		`"\\ud800"`:                                                          `"\\ud800"`,
	} {
		got, err := Canonicalize([]byte(raw))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q %v, want %q", raw, got, err, want)
		}
	}
}

func TestInvalidJSON(t *testing.T) {
	for _, s := range []string{`{"a":1,"a":2}`, `[{"b":0,"\u0062":1}]`, `{"😀":1,"\ud83d\ude00":2}`, `"\ud800"`, `"\udc00"`, `"\ud800\u0000"`, `"\u12"`, "\"\xff\"", `{} {}`, `{}!`, `[1,]`, `{"x":1,}`, `{}]`, `01`, "", "NaN", "Infinity", "-Infinity", "9007199254740992", "-9007199254740992", "9007199254740993.0", "9.007199254740992e15", "1e999", "1e-999", "0.90000000000000001", "1.0000000000000001", "333333333.33333329"} {
		if b, err := Canonicalize([]byte(s)); err == nil {
			t.Errorf("accepted %q as %s", s, b)
		}
	}
}

func TestPayloadSHA256(t *testing.T) {
	const original = `{"a":1,"b":2}`
	want := sha256.Sum256([]byte(original))
	for s, equal := range map[string]bool{original: true, ` { "b":2.0, "a":1e0 } `: true, `{"a":1,"b":2,"mode":"batch"}`: false, `{"a":1,"b":2,"x-extra":null}`: false} {
		got, err := PayloadSHA256([]byte(s))
		if err != nil || (got == want) != equal {
			t.Error(s, err)
		}
	}
}
