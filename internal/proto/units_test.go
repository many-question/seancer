package proto

import "testing"

func TestQuantities(t *testing.T) {
	for _, c := range []struct {
		parse   func(string) (int64, error)
		valid   map[string]int64
		invalid []string
	}{
		{ParseSeconds, map[string]int64{"1s": 1, "0.01m": 1, "2h": 7200, "1.5d": 129600, "1.00000000000000001s": 2, "9223372036854775807s": 1<<63 - 1}, []string{"0s", "-2m", "3ms", "1", "1GiB", "9223372036854775807.1s", "9999999999999999d"}},
		{ParseBytes, map[string]int64{"1TiB": TiB, "3MiB": 3 * MiB, "1MB": MiB, "1GB": GiB, "0.1MiB": 104858}, []string{"0B", "-1MB", "1TB", "1h", "1e3B", "8388608TiB"}},
		{ParseMemoryMB, map[string]int64{"1B": 1, "1.1MiB": 2, "1.5GiB": 1536, "1TiB": 1 << 20}, []string{"0.0GB", "1mb", ".", ""}},
	} {
		for s, want := range c.valid {
			if got, err := c.parse(s); got != want || err != nil {
				t.Errorf("%q: %d %v, want %d", s, got, err, want)
			}
		}
		for _, s := range c.invalid {
			if _, err := c.parse(s); err == nil {
				t.Errorf("accepted %q", s)
			}
		}
	}
}
