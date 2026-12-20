// Package rank makes order keys for user-ordered lists (fractional indexing).
//
// A rank is a short string. Ordering rows by rank (then by ID, to break rare ties)
// gives the list order, and moving an item only rewrites that item's rank:
//
//	first := rank.Between("", "")      // "a0"
//	next := rank.After(first)          // "a1"
//	mid := rank.Between(first, next)   // "a0V"
//
// Keys compare with plain byte order (SQLite's default collation, Go's <), so a
// projection sorts with ORDER BY rank. Appending and prepending stay short: keys have
// an integer part that grows by one digit only after 62^n inserts at one end.
//
// The algorithm is David Greenspan's, as in rocicorp/fractional-indexing (base 62),
// so the client (M4, offline reorders) can compute the same keys. testdata/vectors.json
// holds the shared golden cases.
package rank

import (
	"errors"
	"fmt"
	"strings"
)

const digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// smallest is the integer part below every key; it can't itself be a key.
var smallest = "A" + strings.Repeat("0", 26)

// ErrRange reports keys out of order or at the end of the key space.
var ErrRange = errors.New("rank: out of range")

// Between returns a key strictly between a and b. An empty a means "before the
// first", an empty b "after the last".
func Between(a, b string) (string, error) {
	if a != "" {
		if err := Validate(a); err != nil {
			return "", err
		}
	}
	if b != "" {
		if err := Validate(b); err != nil {
			return "", err
		}
	}
	if a != "" && b != "" && a >= b {
		return "", fmt.Errorf("%w: %q >= %q", ErrRange, a, b)
	}
	switch {
	case a == "" && b == "":
		return "a" + digits[:1], nil
	case a == "":
		ib := integer(b)
		fb := b[len(ib):]
		if ib == smallest {
			return ib + midpoint("", fb), nil
		}
		if ib < b {
			return ib, nil
		}
		res, ok := decrement(ib)
		if !ok {
			return "", fmt.Errorf("%w: nothing before %q", ErrRange, b)
		}
		return res, nil
	case b == "":
		ia := integer(a)
		fa := a[len(ia):]
		if i, ok := increment(ia); ok {
			return i, nil
		}
		return ia + midpoint(fa, ""), nil
	}
	ia, ib := integer(a), integer(b)
	fa, fb := a[len(ia):], b[len(ib):]
	if ia == ib {
		return ia + midpoint(fa, fb), nil
	}
	i, ok := increment(ia)
	if !ok {
		return "", fmt.Errorf("%w: nothing after %q", ErrRange, a)
	}
	if i < b {
		return i, nil
	}
	return ia + midpoint(fa, ""), nil
}

// After returns a key after a ("" = the first key).
func After(a string) (string, error) { return Between(a, "") }

// Before returns a key before b ("" = the first key).
func Before(b string) (string, error) { return Between("", b) }

// Validate reports whether k is a well-formed key.
func Validate(k string) error {
	if k == "" || k == smallest {
		return fmt.Errorf("rank: invalid key %q", k)
	}
	n, ok := intLen(k[0])
	if !ok || n > len(k) {
		return fmt.Errorf("rank: invalid key %q", k)
	}
	for i := 1; i < len(k); i++ {
		if strings.IndexByte(digits, k[i]) < 0 {
			return fmt.Errorf("rank: invalid key %q", k)
		}
	}
	if len(k) > n && k[len(k)-1] == digits[0] {
		return fmt.Errorf("rank: invalid key %q (trailing zero)", k)
	}
	return nil
}

// midpoint returns a fraction strictly between a and b ("" b = 1). Neither has a
// trailing zero digit.
func midpoint(a, b string) string {
	if b != "" {
		n := 0
		for n < len(b) && digitAt(a, n) == b[n] {
			n++
		}
		if n > 0 {
			return b[:n] + midpoint(tail(a, n), b[n:])
		}
	}
	da := 0
	if a != "" {
		da = strings.IndexByte(digits, a[0])
	}
	db := len(digits)
	if b != "" {
		db = strings.IndexByte(digits, b[0])
	}
	if db-da > 1 {
		return digits[(da+db+1)/2 : (da+db+1)/2+1] // round half up, as the JS original
	}
	if len(b) > 1 {
		return b[:1]
	}
	return digits[da:da+1] + midpoint(tail(a, 1), "")
}

func digitAt(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return digits[0]
}

func tail(s string, n int) string {
	if n >= len(s) {
		return ""
	}
	return s[n:]
}

// intLen is the length of the integer part a head byte announces: a–z are
// non-negative (a = 1 digit), A–Z negative (Z = 1 digit).
func intLen(head byte) (int, bool) {
	switch {
	case head >= 'a' && head <= 'z':
		return int(head-'a') + 2, true
	case head >= 'A' && head <= 'Z':
		return int('Z'-head) + 2, true
	}
	return 0, false
}

func integer(k string) string {
	n, _ := intLen(k[0])
	return k[:n]
}

func increment(x string) (string, bool) {
	head, digs := x[0], []byte(x[1:])
	carry := true
	for i := len(digs) - 1; carry && i >= 0; i-- {
		d := strings.IndexByte(digits, digs[i]) + 1
		if d == len(digits) {
			digs[i] = digits[0]
		} else {
			digs[i] = digits[d]
			carry = false
		}
	}
	if !carry {
		return string(head) + string(digs), true
	}
	switch head {
	case 'Z':
		return "a" + digits[:1], true
	case 'z':
		return "", false
	}
	h := head + 1
	if h > 'a' {
		digs = append(digs, digits[0])
	} else {
		digs = digs[:len(digs)-1]
	}
	return string(h) + string(digs), true
}

func decrement(x string) (string, bool) {
	head, digs := x[0], []byte(x[1:])
	borrow := true
	for i := len(digs) - 1; borrow && i >= 0; i-- {
		d := strings.IndexByte(digits, digs[i]) - 1
		if d == -1 {
			digs[i] = digits[len(digits)-1]
		} else {
			digs[i] = digits[d]
			borrow = false
		}
	}
	if !borrow {
		return string(head) + string(digs), true
	}
	switch head {
	case 'a':
		return "Z" + digits[len(digits)-1:], true
	case 'A':
		return "", false
	}
	h := head - 1
	if h < 'Z' {
		digs = append(digs, digits[len(digits)-1])
	} else {
		digs = digs[:len(digs)-1]
	}
	return string(h) + string(digs), true
}
