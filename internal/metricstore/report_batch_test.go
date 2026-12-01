package metricstore

// Guards the batch writer contract after it stopped copying the batch:
// L15 TestWriteReportBatchReturnsFirstReport

import (
	"context"
	"reflect"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestWriteReportBatchReturnsFirstReport(t *testing.T) {
	useReportTestStore(t, nil)
	at := time.Now().UTC().Add(-time.Minute)
	batch := []v2.Report{
		{UUID: "first-node", UpdatedAt: at, CPU: v2.CPUReport{Usage: 11}},
		{UUID: "second-node", UpdatedAt: at, CPU: v2.CPUReport{Usage: 22}},
	}
	before := append([]v2.Report(nil), batch...)
	ctx := context.Background()

	saved, err := writeReportBatch(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if saved.UUID != "first-node" || saved.CPU.Usage != 11 || !saved.UpdatedAt.Equal(at) {
		t.Fatalf("first report = %+v", saved)
	}
	if !reflect.DeepEqual(batch, before) {
		t.Fatalf("caller slice was modified: %+v", batch)
	}

	// A non-newer timestamp is bumped, and the bump is what the caller gets back.
	again, err := writeReportBatch(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	if !again.UpdatedAt.Equal(at.Add(time.Millisecond)) {
		t.Fatalf("adjusted timestamp = %v, want %v", again.UpdatedAt, at.Add(time.Millisecond))
	}
	if !reflect.DeepEqual(batch, before) {
		t.Fatalf("caller slice was modified on rewrite: %+v", batch)
	}
}
