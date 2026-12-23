package hostnames

import (
	"regexp"
	"strings"
	"testing"
)

// sqlShape is the CHECK constraint from migration 0003_security_constraints.sql,
// written as a Go regexp. Whatever Canonical accepts must also pass the database's own
// check, or a stored hostname would fail at INSERT time (a 500), or worse, Go and SQL
// would disagree about what one host's spelling is. SECURITY_TESTING.md check 8.
var sqlShape = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func FuzzCanonical(f *testing.F) {
	for _, s := range []string{"example.com", "Shop.Example.COM", "shop.example.com.", "K.com",
		"İ.com", "1.2.3.4", "localhost", "a..b", "-a.com", "xn--bcher-kva.example", "a b.com", "",
		strings.Repeat("a", 64) + ".com", "0x7f.1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got, err := Canonical(raw)
		if err != nil {
			return
		}
		if len(got) > 253 || !sqlShape.MatchString(got) {
			t.Fatalf("Canonical(%q) = %q, which the database CHECK refuses", raw, got)
		}
		for i := 0; i < len(got); i++ {
			if got[i] >= 0x80 || (got[i] >= 'A' && got[i] <= 'Z') {
				t.Fatalf("Canonical(%q) = %q is not lowercase ASCII", raw, got)
			}
		}
		// One spelling per host: canonicalising again changes nothing, and ASCII case
		// in the input never makes a second spelling.
		if again, err := Canonical(got); err != nil || again != got {
			t.Fatalf("Canonical is not idempotent: %q -> %q -> %q (%v)", raw, got, again, err)
		}
		if up, err := Canonical(strings.ToUpper(raw)); err == nil && up != got {
			t.Fatalf("upper-casing %q gave a second spelling: %q vs %q", raw, up, got)
		}
	})
}
