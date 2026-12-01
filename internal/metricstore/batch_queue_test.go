package metricstore

// Queue and pending-batch bookkeeping tests.
//
// Function index:
//   TestDrainQueueInto        L20  order, limit, growth and empty-queue handling
//   TestDrainQueueIntoAllocs  L45  draining into spare capacity does not allocate
//   TestConsumePending        L63  drops committed items, keeps the backing array
//   TestConsumePendingAllocs  L86  consuming a batch does not allocate
//   BenchmarkDrainQueueInto   L100 reports and pings with spare capacity

import (
	"slices"
	"testing"

	"github.com/komari-monitor/komari/database/models"
	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestDrainQueueInto(t *testing.T) {
	queue := make(chan int, 8)
	for i := 1; i <= 5; i++ {
		queue <- i
	}
	dst := []int{-1}
	dst = drainQueueInto(dst, queue, 3)
	if want := []int{-1, 1, 2, 3}; !slices.Equal(dst, want) {
		t.Fatalf("limited drain = %v, want %v", dst, want)
	}
	if got := len(queue); got != 2 {
		t.Fatalf("queue keeps %d items, want 2", got)
	}
	dst = drainQueueInto(dst, queue, 100)
	if want := []int{-1, 1, 2, 3, 4, 5}; !slices.Equal(dst, want) {
		t.Fatalf("rest drain = %v, want %v", dst, want)
	}
	if got := drainQueueInto(dst, queue, 100); len(got) != len(dst) || &got[0] != &dst[0] {
		t.Fatalf("empty queue changed dst: %v", got)
	}
	if got := drainQueueInto(nil, queue, 0); got != nil {
		t.Fatalf("zero limit returned %v, want nil", got)
	}
}

func TestDrainQueueIntoAllocs(t *testing.T) {
	items := make([]v2.Report, 64)
	queue := make(chan v2.Report, reportBatchQueueSize)
	pending := make([]v2.Report, 0, 1024)
	allocs := testing.AllocsPerRun(100, func() {
		for i := range items {
			queue <- items[i]
		}
		pending = drainQueueInto(pending[:0], queue, cap(queue))
	})
	if allocs != 0 {
		t.Fatalf("drain into spare capacity allocates %.0f times, want 0", allocs)
	}
	if len(pending) != len(items) {
		t.Fatalf("pending has %d reports, want %d", len(pending), len(items))
	}
}

func TestConsumePending(t *testing.T) {
	pending := []int{1, 2, 3, 4, 5}
	backing, capacity := pending[:cap(pending)], cap(pending)
	consumePending(&pending, 2)
	if want := []int{3, 4, 5}; !slices.Equal(pending, want) {
		t.Fatalf("after consuming two: %v, want %v", pending, want)
	}
	if cap(pending) != capacity {
		t.Fatalf("capacity changed from %d to %d", capacity, cap(pending))
	}
	if backing[3] != 0 || backing[4] != 0 {
		t.Fatalf("consumed tail was not cleared: %v", backing)
	}
	consumePending(&pending, 0)
	if len(pending) != 3 {
		t.Fatalf("zero consume changed pending to %v", pending)
	}
	consumePending(&pending, 3)
	if len(pending) != 0 || cap(pending) != capacity {
		t.Fatalf("full consume left len %d cap %d, want 0 and %d", len(pending), cap(pending), capacity)
	}
}

func TestConsumePendingAllocs(t *testing.T) {
	source := make([]int, 512)
	pending := make([]int, 0, 1024)
	allocs := testing.AllocsPerRun(100, func() {
		pending = append(pending[:0], source...)
		consumePending(&pending, len(source))
	})
	if allocs != 0 {
		t.Fatalf("consuming a batch allocates %.0f times, want 0", allocs)
	}
}

var benchPendingLen int

func BenchmarkDrainQueueInto(b *testing.B) {
	b.Run("reports", func(b *testing.B) {
		items := make([]v2.Report, 64)
		queue := make(chan v2.Report, reportBatchQueueSize)
		pending := make([]v2.Report, 0, 1024)
		b.ReportAllocs()
		for b.Loop() {
			for i := range items {
				queue <- items[i]
			}
			pending = drainQueueInto(pending[:0], queue, cap(queue))
		}
		benchPendingLen = len(pending)
	})
	b.Run("pings", func(b *testing.B) {
		items := make([]models.PingRecord, 64)
		queue := make(chan models.PingRecord, pingBatchQueueSize)
		pending := make([]models.PingRecord, 0, 1024)
		b.ReportAllocs()
		for b.Loop() {
			for i := range items {
				queue <- items[i]
			}
			pending = drainQueueInto(pending[:0], queue, cap(queue))
		}
		benchPendingLen = len(pending)
	})
}
