package metricstore

import (
	"context"
	"errors"
	"strconv"
	"testing"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestAppendBoundedPendingDropsOldestAndBoundsCapacity(t *testing.T) {
	var pending []int
	if dropped := appendBoundedPending(&pending, []int{1, 2, 3}, 5); dropped != 0 {
		t.Fatalf("dropped = %d, want 0", dropped)
	}
	if dropped := appendBoundedPending(&pending, []int{4, 5, 6, 7}, 5); dropped != 2 {
		t.Fatalf("dropped = %d, want 2", dropped)
	}
	want := []int{3, 4, 5, 6, 7}
	if len(pending) != len(want) {
		t.Fatalf("len(pending) = %d, want %d", len(pending), len(want))
	}
	for i := range want {
		if pending[i] != want[i] {
			t.Fatalf("pending[%d] = %d, want %d", i, pending[i], want[i])
		}
	}
	if cap(pending) != 5 {
		t.Fatalf("cap(pending) = %d, want bounded cap 5", cap(pending))
	}

	// Incoming larger than maxLen retains only the newest maxLen elements.
	if dropped := appendBoundedPending(&pending, []int{10, 11, 12, 13, 14, 15, 16}, 5); dropped != 7 {
		t.Fatalf("dropped = %d, want 7", dropped)
	}
	want2 := []int{12, 13, 14, 15, 16}
	for i := range want2 {
		if pending[i] != want2[i] {
			t.Fatalf("pending[%d] = %d, want %d", i, pending[i], want2[i])
		}
	}
}

func TestWritePendingReportsBoundedChunksAndPartialRetry(t *testing.T) {
	pending := make([]v2.Report, 7)
	for i := range pending {
		pending[i] = v2.Report{UUID: "node-" + strconv.Itoa(i)}
	}

	var calls [][]string
	failSecond := true
	writer := func(_ context.Context, batch []v2.Report) ([]v2.Report, error) {
		ids := make([]string, len(batch))
		for i, r := range batch {
			ids[i] = r.UUID
		}
		calls = append(calls, ids)
		if failSecond && len(calls) == 2 {
			return nil, errors.New("simulated db stall")
		}
		return batch, nil
	}

	err := writePendingReportsWith(context.Background(), &pending, 3, writer)
	if err == nil {
		t.Fatalf("expected second chunk error")
	}
	// First chunk (3 items) was committed and removed; remaining 4 stay in order.
	if len(pending) != 4 {
		t.Fatalf("len(pending) after partial commit = %d, want 4", len(pending))
	}
	if pending[0].UUID != "node-3" || pending[3].UUID != "node-6" {
		t.Fatalf("unexpected remaining pending range: %s..%s", pending[0].UUID, pending[len(pending)-1].UUID)
	}

	// Retry commits remaining 4 in chunks of 3 + 1 and releases slice backing array.
	failSecond = false
	if err := writePendingReportsWith(context.Background(), &pending, 3, writer); err != nil {
		t.Fatalf("retry writePendingReportsWith failed: %v", err)
	}
	if pending != nil {
		t.Fatalf("expected pending to be nil after full drain, got len=%d cap=%d", len(pending), cap(pending))
	}
	if len(calls) != 4 {
		t.Fatalf("total batch calls = %d, want 4 (3 ok, 3 fail, 3 ok, 1 ok)", len(calls))
	}
	if len(calls[0]) != 3 || len(calls[2]) != 3 || len(calls[3]) != 1 {
		t.Fatalf("unexpected chunk sizes: %v", calls)
	}
}
