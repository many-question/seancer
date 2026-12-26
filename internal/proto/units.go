package proto

import (
	"fmt"
	"math/big"
	"regexp"
)

const (
	MiB = 1 << 20
	GiB = 1 << 30
	TiB = 1 << 40
)

var quantity = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([a-zA-Z]+)$`)
var capacity = map[string]int64{"B": 1, "KiB": 1024, "MiB": MiB, "MB": MiB, "GiB": GiB, "GB": GiB, "TiB": TiB}
var duration = map[string]int64{"s": 1, "m": 60, "h": 3600, "d": 86400}

func ParseBytes(s string) (int64, error)    { return parseQuantity(s, capacity, 1) }
func ParseMemoryMB(s string) (int64, error) { return parseQuantity(s, capacity, MiB) }
func ParseSeconds(s string) (int64, error)  { return parseQuantity(s, duration, 1) }

// Round once, in the target unit. Decimal input must never pass through float64.
func parseQuantity(s string, units map[string]int64, divisor int64) (int64, error) {
	m := quantity.FindStringSubmatch(s)
	if m == nil || units[m[2]] == 0 {
		return 0, fmt.Errorf("invalid quantity %q", s)
	}
	n, ok := new(big.Rat).SetString(m[1])
	if !ok || n.Sign() <= 0 {
		return 0, fmt.Errorf("quantity must be positive: %q", s)
	}
	n.Mul(n, big.NewRat(units[m[2]], divisor))
	q, r := new(big.Int), new(big.Int)
	q.QuoRem(n.Num(), n.Denom(), r)
	if r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("quantity overflows int64: %q", s)
	}
	return q.Int64(), nil
}
