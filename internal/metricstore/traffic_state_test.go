package metricstore

import (
	"testing"
)

// Function index:
//   L14 TestTrafficStateForReusesEntry  same uuid keeps one state, concurrent first lookups included
//   L49 TestTrafficStateForLookupAllocs  existing state lookup performs no allocation
//   L58 BenchmarkTrafficStateLookup     steady-state lookup cost

var benchTrafficSink *reportTrafficState

func TestTrafficStateForReusesEntry(t *testing.T) {
	t.Cleanup(func() {
		deleteReportTrafficState("traffic-state-a")
		deleteReportTrafficState("traffic-state-b")
		deleteReportTrafficState("traffic-state-race")
	})
	first := trafficStateFor("traffic-state-a")
	if first == nil || trafficStateFor("traffic-state-a") != first {
		t.Fatal("existing traffic state was replaced")
	}
	if second := trafficStateFor("traffic-state-b"); second == nil || second == first {
		t.Fatal("distinct agents share one traffic state")
	}

	const racers = 32
	results := make(chan *reportTrafficState, racers)
	start := make(chan struct{})
	for range racers {
		go func() {
			<-start
			results <- trafficStateFor("traffic-state-race")
		}()
	}
	close(start)
	reference := <-results
	for range racers - 1 {
		if got := <-results; got != reference {
			t.Fatal("concurrent first lookups created competing states")
		}
	}
	if reference == nil {
		t.Fatal("concurrent first lookups returned no state")
	}
}

func TestTrafficStateForLookupAllocs(t *testing.T) {
	const key = "traffic-state-allocs"
	reportTrafficStates.Store(key, &reportTrafficState{})
	t.Cleanup(func() { reportTrafficStates.Delete(key) })
	if allocs := testing.AllocsPerRun(100, func() { benchTrafficSink = trafficStateFor(key) }); allocs != 0 {
		t.Fatalf("traffic state lookup allocates %.0f times, want 0", allocs)
	}
}

func BenchmarkTrafficStateLookup(b *testing.B) {
	const key = "bench-traffic-state"
	reportTrafficStates.Store(key, &reportTrafficState{})
	b.Cleanup(func() { reportTrafficStates.Delete(key) })
	b.ReportAllocs()
	for b.Loop() {
		benchTrafficSink = trafficStateFor(key)
	}
}
