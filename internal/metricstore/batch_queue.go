package metricstore

// Queue draining and pending-batch bookkeeping for the report batcher.
//
// drainQueueInto  L11  appends queued items straight into the caller's slice
// consumePending  L33  drops committed items while keeping the backing array

import "slices"

// drainQueueInto appends up to limit queued items to dst without blocking.
func drainQueueInto[T any](dst []T, queue <-chan T, limit int) []T {
	n := min(len(queue), limit)
	if n <= 0 {
		return dst
	}
	if free := cap(dst) - len(dst); free < n {
		dst = slices.Grow(dst, n-free)
	}
	for taken := 0; taken < limit; {
		select {
		case item := <-queue:
			dst = append(dst, item)
			taken++
		default:
			return dst
		}
	}
	return dst
}

// consumePending drops the first n committed items while keeping the backing
// array, so the next drain reuses it instead of growing a new slice.
func consumePending[T any](pending *[]T, n int) {
	remaining := copy(*pending, (*pending)[n:])
	clear((*pending)[remaining:])
	*pending = (*pending)[:remaining]
}
