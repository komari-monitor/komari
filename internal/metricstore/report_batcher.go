package metricstore

// Report batcher: the shared background writer that drains queued agent
// reports and ping records into the metric store. Per-agent traffic counter
// state lives in traffic_state.go; queue helpers live in batch_queue.go.
//
// Function index:
//   StartReportBatcher            L75  start the shared worker
//   StopReportBatcher             L92  flush, then stop
//   FlushReportBatch              L127 synchronous flush for tests and handoff
//   WriteReport                   L159 enqueue one report, or write directly
//   reportBatchWorker.enqueue     L188 bounded report enqueue
//   reportBatchWorker.run         L209 ticker and request loop
//   reportBatchWorker.enqueuePing L247 bounded ping enqueue
//   writePendingReports           L270 commit, or keep for retry
//   writePendingPingRecords       L283 commit pings in slices
//   writeReportBatch              L302 restore counters, map points, commit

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

var reportWriteMu sync.Mutex

const (
	reportBatchInterval     = 3 * time.Second
	reportBatchQueueSize    = 512
	pingBatchQueueSize      = 4096
	pingBatchMaxRecords     = 512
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
	mu                 sync.Mutex
	queue              chan v2.Report
	pingQueue          chan models.PingRecord
	requests           chan reportBatchRequest
	done               chan struct{}
	stopping           bool
	reportsOutstanding int
	pingsOutstanding   int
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
	return saved, nil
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
	if w.reportsOutstanding >= cap(w.queue) {
		return ErrReportBatchQueueFull
	}
	select {
	case w.queue <- report:
		w.reportsOutstanding++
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
	flush := func(ctx context.Context) error {
		pending = drainQueueInto(pending, w.queue, cap(w.queue))
		pendingPings = drainQueueInto(pendingPings, w.pingQueue, cap(w.pingQueue))
		reports, pings := len(pending), len(pendingPings)
		err := errors.Join(writePendingReports(ctx, &pending), writePendingPingRecords(ctx, &pendingPings))
		w.mu.Lock()
		w.reportsOutstanding -= reports - len(pending)
		w.pingsOutstanding -= pings - len(pendingPings)
		w.mu.Unlock()
		return err
	}
	for {
		select {
		case request := <-w.requests:
			err := flush(request.ctx)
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
			if err := flush(context.Background()); err != nil {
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
	if w.pingsOutstanding >= cap(w.pingQueue) {
		return ErrPingBatchQueueFull
	}
	select {
	case w.pingQueue <- record:
		w.pingsOutstanding++
		return nil
	default:
		return ErrPingBatchQueueFull
	}
}

// writePendingReports commits all pending reports as one batch and keeps them
// for the next attempt when the write fails.
func writePendingReports(ctx context.Context, pending *[]v2.Report) error {
	if len(*pending) == 0 {
		return nil
	}
	writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
	defer cancel()
	if _, err := writeReportBatch(writeCtx, *pending); err != nil {
		return err
	}
	consumePending(pending, len(*pending))
	return nil
}

func writePendingPingRecords(ctx context.Context, pending *[]models.PingRecord) error {
	for len(*pending) > 0 {
		batchSize := len(*pending)
		if batchSize > pingBatchMaxRecords {
			batchSize = pingBatchMaxRecords
		}
		writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		err := writePingRecords(writeCtx, (*pending)[:batchSize])
		cancel()
		if err != nil {
			return err
		}
		consumePending(pending, batchSize)
	}
	return nil
}

// writeReportBatch commits the batch without copying it and returns the first
// report with its adjusted timestamp, for the single-report direct path.
func writeReportBatch(ctx context.Context, reports []v2.Report) (v2.Report, error) {
	if len(reports) == 0 {
		return v2.Report{}, nil
	}
	if err := storeOperations.AcquireShared(ctx); err != nil {
		return v2.Report{}, fmt.Errorf("wait for metric store operation before writing reports: %w", err)
	}
	defer storeOperations.ReleaseShared()

	// Serialize baseline reads and commits, including direct writes without
	// the background batcher.
	reportWriteMu.Lock()
	defer reportWriteMu.Unlock()

	s := GetStore()
	if s == nil {
		return v2.Report{}, fmt.Errorf("metric store not enabled")
	}

	var first v2.Report
	points := make([]metric.Point, 0, len(reports)*20)
	pendingStates := make(map[*reportTrafficState]reportTrafficValues)
	for i, report := range reports {
		state := trafficStateFor(report.UUID)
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
		points = appendReportMetricPoints(points, report, trafficUp, trafficDown)
		values.timestamp = report.UpdatedAt
		values.hasUp = true
		values.totalUp = report.Network.TotalUp
		values.totalUpAt = report.UpdatedAt
		values.hasDown = true
		values.totalDown = report.Network.TotalDown
		values.totalDownAt = report.UpdatedAt
		pendingStates[state] = values
		if i == 0 {
			first = report
		}
	}

	if err := s.WriteBatch(ctx, points); err != nil {
		return v2.Report{}, err
	}

	// Advance counters and timestamps only after success. Retried batches
	// must replace the same samples, not manufacture resets or new timestamps.
	for state, values := range pendingStates {
		state.mu.Lock()
		state.reportTrafficValues = values
		state.mu.Unlock()
	}

	return first, nil
}
