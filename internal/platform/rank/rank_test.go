package rank

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
)

// The golden vectors are shared with the TypeScript port (M4): "!" means an error.
func TestVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases [][3]string
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got, err := Between(c[0], c[1])
		if c[2] == "!" {
			if err == nil {
				t.Errorf("Between(%q, %q) = %q, want an error", c[0], c[1], got)
			}
			continue
		}
		if err != nil || got != c[2] {
			t.Errorf("Between(%q, %q) = %q, %v; want %q", c[0], c[1], got, err, c[2])
		}
	}
}

// Random inserts anywhere keep every key valid, distinct and in order.
func TestRandomInsertsStayOrdered(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	keys := []string{}
	for range 5000 {
		i := r.IntN(len(keys) + 1)
		var a, b string
		if i > 0 {
			a = keys[i-1]
		}
		if i < len(keys) {
			b = keys[i]
		}
		k, err := Between(a, b)
		if err != nil {
			t.Fatalf("Between(%q, %q): %v", a, b, err)
		}
		if err := Validate(k); err != nil || (a != "" && k <= a) || (b != "" && k >= b) {
			t.Fatalf("Between(%q, %q) = %q (%v)", a, b, k, err)
		}
		keys = slices.Insert(keys, i, k)
	}
	if !slices.IsSorted(keys) {
		t.Fatal("not sorted")
	}
}

// Appending (the common case) keeps keys short.
func TestAppendStaysShort(t *testing.T) {
	k := ""
	for range 10000 {
		var err error
		if k, err = After(k); err != nil {
			t.Fatal(err)
		}
	}
	if len(k) > 4 {
		t.Fatalf("after 10k appends the key is %q", k)
	}
}
