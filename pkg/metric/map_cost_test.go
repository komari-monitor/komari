package metric

// Function index: L24 mapCostCases L68 TestMetricCost L81 BenchmarkMetricCost

// mapCostCases exercises the stored JSON forms and their ownership rules.
import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

type costCase struct {
	name  string
	limit int
	run   func()
}

var costText, costHash string
var costMap map[string]string

func mapCostCases(t testing.TB) []costCase {
	tags := map[string]string{"rack": strings.Repeat("<&台", 64), "id": "A"}
	encoded, _ := json.Marshal(tags)
	sum := sha256.Sum256(encoded)
	hash := hex.EncodeToString(sum[:])
	return []costCase{
		{"R31EncodeEmpty", 0, func() {
			costText, _ = encodeMap(nil)
			if costText != "{}" {
				t.Fatal(costText)
			}
		}},
		{"R32DecodeEmpty", 1, func() {
			var err error
			costMap, err = decodeMapString("{}")
			if err != nil || costMap == nil || len(costMap) != 0 {
				t.Fatal(costMap, err)
			}
		}},
		{"R33DecodeBytes", -1, func() {
			var err error
			costMap, err = decodeMap(encoded)
			if err != nil || !maps.Equal(costMap, tags) {
				t.Fatal(costMap, err)
			}
		}},
		{"R34RollupTags", -1, func() {
			var err error
			costMap, err = rollupTagsFromJSON(`{"a":"1"}`)
			if err != nil || costMap["a"] != "1" {
				t.Fatal(costMap, err)
			}
			costMap["a"] = "2"
		}},
		{"R35Fingerprint", -1, func() {
			var err error
			costHash, costText, err = tagsFingerprint(tags)
			if err != nil || costHash != hash || costText != string(encoded) {
				t.Fatal(costHash, err)
			}
		}},
	}
}

func TestMetricCost(t *testing.T) {
	for _, suite := range [][]costCase{mapCostCases(t), aggregateCostCases(t), queryCostCases(t), dialectCostCases(t), writeCases(t), planCases(t), storageCosts(t), rawCosts(t)} {
		for _, tc := range suite {
			t.Run(tc.name, func(t *testing.T) {
				n := testing.AllocsPerRun(30, tc.run)
				t.Logf("allocs/op %.0f", n)
				if tc.limit >= 0 && n > float64(tc.limit) {
					t.Fatalf("want at most %d allocations", tc.limit)
				}
			})
		}
	}
}
func BenchmarkMetricCost(b *testing.B) {
	for _, suite := range [][]costCase{mapCostCases(b), aggregateCostCases(b), queryCostCases(b), dialectCostCases(b), writeCases(b), planCases(b), storageCosts(b), rawCosts(b)} {
		for _, tc := range suite {
			b.Run(tc.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					tc.run()
				}
			})
		}
	}
}
