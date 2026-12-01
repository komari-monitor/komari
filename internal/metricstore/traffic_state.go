package metricstore

// Per-agent traffic counter state carried between report batches. The
// registry is keyed by agent UUID and read for every ingested report.
//
// Function index:
//   trafficStateFor           L37  lookup, allocating only on first sight
//   deleteReportTrafficState  L45  drop one agent's state
//   clearReportTrafficStates  L49  drop every agent's state

import (
	"sync"
	"time"
)

type reportTrafficState struct {
	mu sync.Mutex

	reportTrafficValues
}

type reportTrafficValues struct {
	initialized bool
	timestamp   time.Time
	hasUp       bool
	totalUp     int64
	totalUpAt   time.Time
	hasDown     bool
	totalDown   int64
	totalDownAt time.Time
}

var reportTrafficStates sync.Map

// trafficStateFor returns the counter state for an agent, creating it on first
// use. A plain Load runs first so steady-state lookups allocate nothing.
func trafficStateFor(uuid string) *reportTrafficState {
	if value, ok := reportTrafficStates.Load(uuid); ok {
		return value.(*reportTrafficState)
	}
	value, _ := reportTrafficStates.LoadOrStore(uuid, &reportTrafficState{})
	return value.(*reportTrafficState)
}

func deleteReportTrafficState(entityID string) {
	reportTrafficStates.Delete(entityID)
}

func clearReportTrafficStates() {
	reportTrafficStates.Range(func(key, _ any) bool {
		reportTrafficStates.Delete(key)
		return true
	})
}
