package metricstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	logger "github.com/komari-monitor/komari/utils/log"

	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/metric"
	v2 "github.com/komari-monitor/komari/protocol/v2"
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

var (
	reportTrafficStates sync.Map
	reportWriteMu       sync.Mutex
)

const (
	reportBatchInterval     = 3 * time.Second
	reportBatchQueueSize    = 512
	reportBatchMaxRecords   = 256
	reportPendingMaxRecords = 2048
	pingBatchQueueSize      = 4096
	pingBatchMaxRecords     = 512
	pingPendingMaxRecords   = 8192
	reportBatchWriteTimeout = 10 * time.Second
	// Longer gaps have no reliable per-bucket traffic attribution.
	maxTrafficReportGap = 15 * time.Minute
)

var (
	reportBatcherMu sync.Mutex
	reportBatcher   *reportBatchWorker
)

var (
	ErrReportBatchQueueFull = errors.New("metric report batch queue is full")
	ErrReportBatchStopped   = errors.New("metric report batcher is stopped")
	ErrPingBatchQueueFull   = errors.New("ping batch queue is full")
)

type reportBatchRequest struct {
	ctx  context.Context
	done chan error
	stop bool
}

type reportBatchWorker struct {
	mu        sync.Mutex
	queue     chan v2.Report
	pingQueue chan models.PingRecord
	requests  chan reportBatchRequest
	done      chan struct{}
	stopping  bool
}

// StartReportBatcher starts the shared report writer. Exact samples are kept in
// the short raw window while the same writes update in-memory minute buckets.
func StartReportBatcher() {
	reportBatcherMu.Lock()
	defer reportBatcherMu.Unlock()
	if reportBatcher != nil {
		return
	}
	worker := &reportBatchWorker{
		queue:     make(chan v2.Report, reportBatchQueueSize),
		pingQueue: make(chan models.PingRecord, pingBatchQueueSize),
		requests:  make(chan reportBatchRequest, 1),
		done:      make(chan struct{}),
	}
	reportBatcher = worker
	go worker.run()
}

// StopReportBatcher stops the report writer after flushing all queued reports.
func StopReportBatcher(ctx context.Context) error {
	reportBatcherMu.Lock()
	worker := reportBatcher
	if worker == nil {
		reportBatcherMu.Unlock()
		return nil
	}
	worker.mu.Lock()
	worker.stopping = true
	worker.mu.Unlock()
	reportBatcherMu.Unlock()

	request := reportBatchRequest{ctx: ctx, done: make(chan error, 1), stop: true}
	select {
	case worker.requests <- request:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.done:
		<-worker.done
		reportBatcherMu.Lock()
		if reportBatcher == worker {
			reportBatcher = nil
		}
		reportBatcherMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FlushReportBatch synchronously flushes the current queue. It is useful for
// controlled handoff points and deterministic tests; normal operation uses the
// worker ticker and the active mode's flush interval.
func FlushReportBatch(ctx context.Context) error {
	reportBatcherMu.Lock()
	worker := reportBatcher
	reportBatcherMu.Unlock()
	if worker == nil {
		return nil
	}
	request := reportBatchRequest{ctx: ctx, done: make(chan error, 1)}
	worker.mu.Lock()
	stopping := worker.stopping
	worker.mu.Unlock()
	if stopping {
		return ErrReportBatchStopped
	}
	select {
	case worker.requests <- request:
	case <-worker.done:
		return ErrReportBatchStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WriteReport persists one agent report and adds it to in-memory minute
// summaries using the same server receive time. Traffic deltas remain summable
// after rollup.
func WriteReport(ctx context.Context, report v2.Report) (v2.Report, error) {
	if report.UUID == "" {
		return v2.Report{}, fmt.Errorf("report UUID is required")
	}
	if report.UpdatedAt.IsZero() {
		return v2.Report{}, fmt.Errorf("report receive time is required")
	}
	report.UpdatedAt = report.UpdatedAt.UTC()
	if GetStore() == nil {
		return v2.Report{}, fmt.Errorf("metric store not enabled")
	}

	reportBatcherMu.Lock()
	worker := reportBatcher
	reportBatcherMu.Unlock()
	if worker != nil {
		if err := worker.enqueue(ctx, report); err != nil {
			return v2.Report{}, err
		}
		return report, nil
	}

	saved, err := writeReportBatch(ctx, []v2.Report{report})
	if err != nil {
		return v2.Report{}, err
	}
	return saved[0], nil
}

func (w *reportBatchWorker) enqueue(ctx context.Context, report v2.Report) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return ErrReportBatchStopped
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case w.queue <- report:
		return nil
	default:
		return ErrReportBatchQueueFull
	}
}

func (w *reportBatchWorker) run() {
	ticker := time.NewTicker(reportBatchInterval)
	defer ticker.Stop()

	var pending []v2.Report
	var pendingPings []models.PingRecord
	for {
		select {
		case request := <-w.requests:
			if dropped := appendBoundedPending(&pending, drainQueue(w.queue, reportBatchQueueSize), reportPendingMaxRecords); dropped > 0 {
				logger.Errorf("metricstore", "dropped %d oldest pending metric reports (backlog limit %d reached)", dropped, reportPendingMaxRecords)
			}
			if dropped := appendBoundedPending(&pendingPings, drainQueue(w.pingQueue, pingBatchQueueSize), pingPendingMaxRecords); dropped > 0 {
				logger.Errorf("metricstore", "dropped %d oldest pending ping records (backlog limit %d reached)", dropped, pingPendingMaxRecords)
			}
			err := errors.Join(
				writePendingReports(request.ctx, &pending),
				writePendingPingRecords(request.ctx, &pendingPings),
			)
			if request.stop {
				if err != nil {
					logger.Errorf("metricstore", "failed to flush metric report batch during shutdown: %v", err)
				}
				close(w.done)
				request.done <- err
				return
			}
			request.done <- err
		case <-ticker.C:
			if dropped := appendBoundedPending(&pendingPings, drainQueue(w.pingQueue, pingBatchQueueSize), pingPendingMaxRecords); dropped > 0 {
				logger.Errorf("metricstore", "dropped %d oldest pending ping records (backlog limit %d reached)", dropped, pingPendingMaxRecords)
			}
			if err := writePendingPingRecords(context.Background(), &pendingPings); err != nil {
				logger.Errorf("metricstore", "failed to flush ping batch: %v", err)
			}
			if dropped := appendBoundedPending(&pending, drainQueue(w.queue, reportBatchQueueSize), reportPendingMaxRecords); dropped > 0 {
				logger.Errorf("metricstore", "dropped %d oldest pending metric reports (backlog limit %d reached)", dropped, reportPendingMaxRecords)
			}
			if err := writePendingReports(context.Background(), &pending); err != nil {
				logger.Errorf("metricstore", "failed to flush metric report batch: %v", err)
			}
		}
	}
}

func (w *reportBatchWorker) enqueuePing(ctx context.Context, record models.PingRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return ErrReportBatchStopped
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case w.pingQueue <- record:
		return nil
	default:
		return ErrPingBatchQueueFull
	}
}

// drainQueue takes up to limit queued items without blocking.
func drainQueue[T any](queue <-chan T, limit int) []T {
	n := min(len(queue), limit)
	if n <= 0 {
		return nil
	}
	items := make([]T, 0, n)
	for len(items) < limit {
		select {
		case item := <-queue:
			items = append(items, item)
		default:
			return items
		}
	}
	return items
}

// appendBoundedPending appends incoming items to pending while enforcing a hard
// maximum backlog size. When overloaded (e.g. a stalled database), it drops the
// oldest entries and compacts into a freshly sized slice so memory cannot grow
// without bound.
func appendBoundedPending[T any](pending *[]T, incoming []T, maxLen int) int {
	if len(incoming) == 0 {
		return 0
	}
	if maxLen <= 0 {
		*pending = append(*pending, incoming...)
		return 0
	}
	total := len(*pending) + len(incoming)
	if total <= maxLen {
		*pending = append(*pending, incoming...)
		return 0
	}
	dropped := total - maxLen
	next := make([]T, maxLen)
	if dropped >= len(*pending) {
		copy(next, incoming[dropped-len(*pending):])
	} else {
		kept := copy(next, (*pending)[dropped:])
		copy(next[kept:], incoming)
	}
	*pending = next
	return dropped
}

// advancePending removes consumed leading elements, zeroes their references for
// GC, and releases oversized backing arrays once drained.
func advancePending[T any](pending *[]T, consumed int) {
	if consumed <= 0 {
		return
	}
	s := *pending
	if consumed >= len(s) {
		clear(s)
		*pending = nil
		return
	}
	clear(s[:consumed])
	remaining := len(s) - consumed
	if remaining <= cap(s)/2 {
		compacted := make([]T, remaining)
		copy(compacted, s[consumed:])
		*pending = compacted
		return
	}
	*pending = s[consumed:]
}

// writePendingReports commits pending reports in bounded chunks so a large
// backlog cannot trigger oversized allocations or repeated full-batch timeouts.
func writePendingReports(ctx context.Context, pending *[]v2.Report) error {
	return writePendingReportsWith(ctx, pending, reportBatchMaxRecords, writeReportBatch)
}

func writePendingReportsWith(
	ctx context.Context,
	pending *[]v2.Report,
	maxBatch int,
	writer func(context.Context, []v2.Report) ([]v2.Report, error),
) error {
	if maxBatch <= 0 {
		maxBatch = reportBatchMaxRecords
	}
	for len(*pending) > 0 {
		batchSize := min(len(*pending), maxBatch)
		writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		_, err := writer(writeCtx, (*pending)[:batchSize])
		cancel()
		if err != nil {
			return err
		}
		advancePending(pending, batchSize)
	}
	return nil
}

func writePendingPingRecords(ctx context.Context, pending *[]models.PingRecord) error {
	for len(*pending) > 0 {
		batchSize := min(len(*pending), pingBatchMaxRecords)
		writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		err := writePingRecords(writeCtx, (*pending)[:batchSize])
		cancel()
		if err != nil {
			return err
		}
		advancePending(pending, batchSize)
	}
	return nil
}

func writeReportBatch(ctx context.Context, reports []v2.Report) ([]v2.Report, error) {
	if len(reports) == 0 {
		return nil, nil
	}
	if err := storeOperations.AcquireShared(ctx); err != nil {
		return nil, fmt.Errorf("wait for metric store operation before writing reports: %w", err)
	}
	defer storeOperations.ReleaseShared()

	// Serialize baseline reads and commits, including direct writes without
	// the background batcher.
	reportWriteMu.Lock()
	defer reportWriteMu.Unlock()

	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}

	prepared := make([]v2.Report, len(reports))
	copy(prepared, reports)
	points := make([]metric.Point, 0, len(reports)*20)
	pendingStates := make(map[*reportTrafficState]reportTrafficValues)
	for i, report := range prepared {
		stateValue, _ := reportTrafficStates.LoadOrStore(report.UUID, &reportTrafficState{})
		state := stateValue.(*reportTrafficState)
		values, ok := pendingStates[state]
		if !ok {
			state.mu.Lock()
			values = state.reportTrafficValues
			state.mu.Unlock()
		}
		if !values.initialized {
			totalUp, hasUp, err := latestReportPoint(ctx, s, MetricNetTotalUp, report.UUID, report.UpdatedAt)
			if err != nil {
				logger.Errorf("metricstore", "failed to restore previous upload counter for %s: %v", report.UUID, err)
			} else {
				values.totalUp = int64(totalUp.Value)
				values.totalUpAt = totalUp.Timestamp
				values.hasUp = hasUp
			}
			totalDown, hasDown, err := latestReportPoint(ctx, s, MetricNetTotalDown, report.UUID, report.UpdatedAt)
			if err != nil {
				logger.Errorf("metricstore", "failed to restore previous download counter for %s: %v", report.UUID, err)
			} else {
				values.totalDown = int64(totalDown.Value)
				values.totalDownAt = totalDown.Timestamp
				values.hasDown = hasDown
			}
			values.initialized = true
			// Keep only the restored baseline on failure. WriteBatch may have
			// accepted raw samples before a rollup flush fails, so restoring
			// again on retry could otherwise read this uncommitted batch.
			state.mu.Lock()
			state.reportTrafficValues = values
			state.mu.Unlock()
		}

		if !values.timestamp.IsZero() && !report.UpdatedAt.After(values.timestamp) {
			report.UpdatedAt = values.timestamp.Add(time.Millisecond)
		}
		trafficUp := int64(0)
		if values.hasUp && !values.totalUpAt.IsZero() && report.UpdatedAt.Sub(values.totalUpAt) <= maxTrafficReportGap {
			trafficUp = TrafficCounterDelta(report.Network.TotalUp, values.totalUp)
		}
		trafficDown := int64(0)
		if values.hasDown && !values.totalDownAt.IsZero() && report.UpdatedAt.Sub(values.totalDownAt) <= maxTrafficReportGap {
			trafficDown = TrafficCounterDelta(report.Network.TotalDown, values.totalDown)
		}
		points = append(points, reportMetricPoints(report, trafficUp, trafficDown)...)
		values.timestamp = report.UpdatedAt
		values.hasUp = true
		values.totalUp = report.Network.TotalUp
		values.totalUpAt = report.UpdatedAt
		values.hasDown = true
		values.totalDown = report.Network.TotalDown
		values.totalDownAt = report.UpdatedAt
		pendingStates[state] = values
		prepared[i] = report
	}

	if err := s.WriteBatch(ctx, points); err != nil {
		return nil, err
	}

	// Advance counters and timestamps only after success. Retried batches
	// must replace the same samples, not manufacture resets or new timestamps.
	for state, values := range pendingStates {
		state.mu.Lock()
		state.reportTrafficValues = values
		state.mu.Unlock()
	}

	return prepared, nil
}
