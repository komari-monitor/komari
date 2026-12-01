package metric

// Function index: L13 aggregateCostCases L51 queryCostCases

// aggregateCostCases checks independent output tags, UTC buckets and sample statistics.
import (
	"math"
	"strings"
	"testing"
	"time"
)

func aggregateCostCases(t testing.TB) []costCase {
	start := time.Unix(0, 0).UTC()
	points := make([]Point, 256)
	tagged := make([]Point, 32)
	for i := range points {
		points[i] = Point{Timestamp: start.Add(time.Duration(i) * time.Second), Value: float64(i % 16)}
	}
	for i := range tagged {
		tagged[i] = points[i]
		tagged[i].Tags = map[string]string{"rack": "a"}
	}
	q := AggregateQuery{Query: Query{MetricName: "cpu", EntityID: "e", Start: start, End: start.Add(time.Hour)}, Interval: 16 * time.Second, Aggregation: AggSum}
	return []costCase{
		{"R36UntaggedBuckets", 100, func() {
			out, err := AggregatePoints(points, q)
			if err != nil || len(out) != 16 || out[0].Value != 120 || out[0].Tags == nil || out[0].Bucket != start {
				t.Fatal(out, err)
			}
		}},
		{"R37BucketTags", -1, func() {
			out, err := AggregatePoints(tagged, q)
			if err != nil || len(out) != 2 {
				t.Fatal(err)
			}
			out[0].Tags["rack"] = "z"
			if out[1].Tags["rack"] != "a" || tagged[0].Tags["rack"] != "a" {
				t.Fatal("tag alias")
			}
		}},
		{"R38Summary", 1, func() {
			s, err := CalculateStats(points)
			if err != nil || s.Count != 256 || s.Sum != 1920 || s.Min != 0 || s.Max != 15 || s.Avg != 7.5 || s.StdDev != math.Sqrt(21.25) || s.Rate != 240.0/255 {
				t.Fatal(s, err)
			}
		}},
	}
}

func queryCostCases(t testing.TB) []costCase {
	parts := []string{"m=?", "rack=?", "time>=?", "time<?", "count>0", "enabled=?"}
	want := strings.Join(parts, " AND ")
	return []costCase{
		{"R39PercentileName", 0, func() {
			costText = string(Pxx(95))
			if costText != "p95" {
				t.Fatal(costText)
			}
		}},
		{"R40PercentileParse", 0, func() {
			f, ok := parsePercentile(AggP99)
			if !ok || f != 0.99 {
				t.Fatal(f)
			}
		}},
		{"R41PercentileSQL", 0, func() {
			var ok bool
			costText, ok = percentileFractionString(AggP95)
			if !ok || costText != "0.95" {
				t.Fatal(costText)
			}
		}},
		{"R42JoinFilters", 1, func() {
			costText = joinSQLWith(parts, " AND ")
			if costText != want {
				t.Fatal(costText)
			}
		}},
	}
}
