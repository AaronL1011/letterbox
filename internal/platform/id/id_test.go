package id

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMonotonicAndVersion(t *testing.T) {
	prev := New()
	for range 10_000 {
		u := New()
		if u.String() <= prev.String() {
			t.Fatalf("not increasing: %s then %s", prev, u)
		}
		if u[6]>>4 != 7 || u[8]>>6 != 2 {
			t.Fatalf("bad version/variant: %s", u)
		}
		prev = u
	}
	if d := time.Since(prev.Time()); d < -time.Second || d > time.Minute {
		t.Fatalf("time = %v", prev.Time())
	}
}

func TestRoundTrip(t *testing.T) {
	u := New()
	p, err := Parse(u.String())
	if err != nil || p != u {
		t.Fatal(err)
	}
	b, _ := json.Marshal(struct{ ID ID }{u})
	var v struct{ ID ID }
	if err := json.Unmarshal(b, &v); err != nil || v.ID != u {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "x", "0190a000-0000-7000-8000-00000000000g", "0190a0000000-7000-8000-0000000000001"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestDerive(t *testing.T) {
	a, b := Derive("auth.email", "a@x.io"), Derive("auth.email", "a@x.io")
	if a != b || a == Derive("auth.email", "b@x.io") || a == Derive("other", "a@x.io") {
		t.Fatal("Derive must be deterministic and namespace-separated")
	}
	if a[6]>>4 != 8 || a[8]>>6 != 2 {
		t.Fatalf("want UUIDv8, got %s", a)
	}
	if _, err := Parse(a.String()); err != nil {
		t.Fatal(err)
	}
}
