package metricstore

// A failed flush must not free capacity until the accepted reports have been persisted.
import (
	"context"
	"errors"
	"github.com/komari-monitor/komari/database/models"
	v2 "github.com/komari-monitor/komari/protocol/v2"
	"testing"
)

func TestFailedFlushRetainsCapacity(t *testing.T) {
	w := &reportBatchWorker{queue: make(chan v2.Report, 1), pingQueue: make(chan models.PingRecord, 1), requests: make(chan reportBatchRequest), done: make(chan struct{})}
	go w.run()
	ctx := context.Background()
	flush := func(stop bool) error {
		r := reportBatchRequest{ctx: ctx, done: make(chan error, 1), stop: stop}
		w.requests <- r
		return <-r.done
	}
	defer flush(true)
	if err := w.enqueue(ctx, v2.Report{UUID: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := w.enqueuePing(ctx, models.PingRecord{Client: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := flush(false); err == nil {
		t.Fatal("unavailable store accepted write")
	}
	if err := w.enqueue(ctx, v2.Report{}); !errors.Is(err, ErrReportBatchQueueFull) {
		t.Errorf("report pressure: %v", err)
	}
	if err := w.enqueuePing(ctx, models.PingRecord{}); !errors.Is(err, ErrPingBatchQueueFull) {
		t.Errorf("ping pressure: %v", err)
	}
}
