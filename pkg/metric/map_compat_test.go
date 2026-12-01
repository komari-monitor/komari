package metric

// Function index: L13 TestMapColumnForms L46 TestBindNumbering L56 TestPercentileSpellings

// TestMapColumnForms covers SQL driver values and malformed stored data.
// TestBindNumbering and TestPercentileSpellings exercise arbitrary values outside the fast paths.
import (
	"encoding/json"
	"strconv"
	"testing"
)

func TestMapColumnForms(t *testing.T) {
	for _, v := range []any{nil, "", "{}", "null", " \nnull ", []byte(nil), []byte("{}"), []byte("null")} {
		a, err := decodeMap(v)
		if err != nil || a == nil || len(a) != 0 {
			t.Fatalf("%q: %v, %v", v, a, err)
		}
		a["mutated"] = "yes"
		b, err := decodeMap(v)
		if err != nil || len(b) != 0 {
			t.Fatalf("shared empty map: %q", v)
		}
	}
	for _, v := range []any{"[", []byte("{bad"), []byte(`{"a":42}`), int64(1)} {
		if _, err := decodeMap(v); err == nil {
			t.Fatalf("accepted invalid column %q", v)
		}
	}
	for _, m := range []map[string]string{nil, {}, {"a": "\xff\u2028<&"}} {
		want := "{}"
		if m != nil {
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			want = string(b)
		}
		_, got, err := tagsFingerprint(m)
		if err != nil || got != want {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
}

func TestBindNumbering(t *testing.T) {
	pg := postgresDialect{}
	for _, n := range []int{-int(^uint(0)>>1) - 1, -1, 0, 1, 999, int(^uint(0) >> 1)} {
		want := "$" + strconv.Itoa(n)
		if pg.placeholder(n) != want || pg.jsonPlaceholder(n) != want+"::jsonb" {
			t.Fatal(n)
		}
	}
}

func TestPercentileSpellings(t *testing.T) {
	for _, test := range []struct {
		p     float64
		name  Aggregation
		upper Aggregation
		text  string
	}{{50, "p50", "P50", "0.5"}, {95, "p95", "P95", "0.95"}, {99, "p99", "P99", "0.99"}, {37.5, "p37.5", "P37.5", "0.375"}} {
		if got := Pxx(test.p); got != test.name {
			t.Fatal(got)
		}
		for _, spelling := range []Aggregation{test.name, test.upper} {
			f, ok := parsePercentile(spelling)
			s, okSQL := percentileFractionString(spelling)
			if !ok || !okSQL || f != test.p/100 || s != test.text {
				t.Fatal(spelling, f, s)
			}
		}
	}
}
