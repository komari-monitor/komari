package metricstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/models"
	v2 "github.com/komari-monitor/komari/protocol/v2"
	logger "github.com/komari-monitor/komari/utils/log"
)

type reportTrafficState struct {
	mu sync.Mutex
	reportTrafficValues
}

type reportTrafficValues struct {
	initialized            bool
	timestamp              time.Time
	hasUp, hasDown         bool
	totalUp, totalDown     int64
	totalUpAt, totalDownAt time.Time
}

const (
	reportBatchInterval     = 3 * time.Second
	reportBatchQueueSize    = 512
	reportBatchMaxRecords   = 256
	reportPendingMaxRecords = 2048
	pingBatchQueueSize      = 4096
	pingBatchMaxRecords     = 512
	pingPendingMaxRecords   = 8192
	reportBatchWriteTimeout = 10 * time.Second
	maxTrafficReportGap     = 15 * time.Minute
	maxResetAwareDelta      = int64(64 << 30)
)

var (
	ErrReportBatchQueueFull = errors.New("metric report batch queue is full")
	ErrReportBatchStopped   = errors.New("metric report batcher is stopped")
	ErrPingBatchQueueFull   = errors.New("ping batch queue is full")

	reportTrafficStates sync.Map
	reportWriteMu       sync.Mutex
	reportBatcherMu     sync.Mutex
	reportBatcher       *reportBatchWorker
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

func StartReportBatcher() {
	reportBatcherMu.Lock()
	defer reportBatcherMu.Unlock()
	if reportBatcher != nil {
		return
	}
	w := &reportBatchWorker{
		queue:     make(chan v2.Report, reportBatchQueueSize),
		pingQueue: make(chan models.PingRecord, pingBatchQueueSize),
		requests:  make(chan reportBatchRequest, 1),
		done:      make(chan struct{}),
	}
	reportBatcher = w
	go w.run()
}

func StopReportBatcher(ctx context.Context) error {
	reportBatcherMu.Lock()
	w := reportBatcher
	if w == nil {
		reportBatcherMu.Unlock()
		return nil
	}
	w.mu.Lock()
	w.stopping = true
	w.mu.Unlock()
	reportBatcherMu.Unlock()

	req := reportBatchRequest{ctx: ctx, done: make(chan error, 1), stop: true}
	select {
	case w.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		<-w.done
		reportBatcherMu.Lock()
		if reportBatcher == w {
			reportBatcher = nil
		}
		reportBatcherMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func FlushReportBatch(ctx context.Context) error {
	reportBatcherMu.Lock()
	w := reportBatcher
	reportBatcherMu.Unlock()
	if w == nil {
		return nil
	}
	w.mu.Lock()
	stopping := w.stopping
	w.mu.Unlock()
	if stopping {
		return ErrReportBatchStopped
	}
	req := reportBatchRequest{ctx: ctx, done: make(chan error, 1)}
	select {
	case w.requests <- req:
	case <-w.done:
		return ErrReportBatchStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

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
	w := reportBatcher
	reportBatcherMu.Unlock()
	if w != nil {
		if err := enqueueItem(ctx, &w.mu, &w.stopping, w.queue, report, ErrReportBatchQueueFull); err != nil {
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

func WritePingRecord(ctx context.Context, rec models.PingRecord) error {
	if GetStore() == nil {
		return fmt.Errorf("metric store not enabled")
	}
	reportBatcherMu.Lock()
	w := reportBatcher
	reportBatcherMu.Unlock()
	if w != nil {
		return enqueueItem(ctx, &w.mu, &w.stopping, w.pingQueue, rec, ErrPingBatchQueueFull)
	}
	return writePingRecords(ctx, []models.PingRecord{rec})
}

func enqueueItem[T any](ctx context.Context, mu *sync.Mutex, stopping *bool, ch chan T, item T, fullErr error) error {
	mu.Lock()
	defer mu.Unlock()
	if *stopping {
		return ErrReportBatchStopped
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case ch <- item:
		return nil
	default:
		return fullErr
	}
}

func (w *reportBatchWorker) run() {
	ticker := time.NewTicker(reportBatchInterval)
	defer ticker.Stop()
	var pending []v2.Report
	var pendingPings []models.PingRecord

	drain := func() {
		if d := appendBoundedPending(&pending, drainQueue(w.queue, reportBatchQueueSize), reportPendingMaxRecords); d > 0 {
			logger.Errorf("metricstore", "dropped %d oldest pending metric reports (backlog limit %d reached)", d, reportPendingMaxRecords)
		}
		if d := appendBoundedPending(&pendingPings, drainQueue(w.pingQueue, pingBatchQueueSize), pingPendingMaxRecords); d > 0 {
			logger.Errorf("metricstore", "dropped %d oldest pending ping records (backlog limit %d reached)", d, pingPendingMaxRecords)
		}
	}

	for {
		select {
		case req := <-w.requests:
			drain()
			err := errors.Join(
				writePendingBatches(req.ctx, &pending, reportBatchMaxRecords, func(c context.Context, b []v2.Report) error { _, e := writeReportBatch(c, b); return e }),
				writePendingBatches(req.ctx, &pendingPings, pingBatchMaxRecords, writePingRecords),
			)
			if req.stop {
				if err != nil {
					logger.Errorf("metricstore", "failed to flush metric report batch during shutdown: %v", err)
				}
				close(w.done)
				req.done <- err
				return
			}
			req.done <- err
		case <-ticker.C:
			drain()
			if err := writePendingBatches(context.Background(), &pendingPings, pingBatchMaxRecords, writePingRecords); err != nil {
				logger.Errorf("metricstore", "failed to flush ping batch: %v", err)
			}
			if err := writePendingBatches(context.Background(), &pending, reportBatchMaxRecords, func(c context.Context, b []v2.Report) error { _, e := writeReportBatch(c, b); return e }); err != nil {
				logger.Errorf("metricstore", "failed to flush metric report batch: %v", err)
			}
		}
	}
}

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

func appendBoundedPending[T any](pending *[]T, incoming []T, maxLen int) int {
	if len(incoming) == 0 {
		return 0
	}
	if maxLen <= 0 || len(*pending)+len(incoming) <= maxLen {
		*pending = append(*pending, incoming...)
		return 0
	}
	dropped := len(*pending) + len(incoming) - maxLen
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
	rem := len(s) - consumed
	if rem <= cap(s)/2 {
		c := make([]T, rem)
		copy(c, s[consumed:])
		*pending = c
		return
	}
	*pending = s[consumed:]
}

func writePendingBatches[T any](ctx context.Context, pending *[]T, maxBatch int, writer func(context.Context, []T) error) error {
	if maxBatch <= 0 {
		maxBatch = reportBatchMaxRecords
	}
	for len(*pending) > 0 {
		n := min(len(*pending), maxBatch)
		wctx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		err := writer(wctx, (*pending)[:n])
		cancel()
		if err != nil {
			return err
		}
		advancePending(pending, n)
	}
	return nil
}

func writePendingReports(ctx context.Context, pending *[]v2.Report) error {
	return writePendingReportsWith(ctx, pending, reportBatchMaxRecords, writeReportBatch)
}

func writePendingReportsWith(ctx context.Context, pending *[]v2.Report, maxBatch int, writer func(context.Context, []v2.Report) ([]v2.Report, error)) error {
	return writePendingBatches(ctx, pending, maxBatch, func(c context.Context, b []v2.Report) error { _, err := writer(c, b); return err })
}

func writeReportBatch(ctx context.Context, reports []v2.Report) ([]v2.Report, error) {
	if len(reports) == 0 {
		return nil, nil
	}
	if err := storeOperations.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("wait for metric store operation before writing reports: %w", err)
	}
	defer storeOperations.Release(1)

	reportWriteMu.Lock()
	defer reportWriteMu.Unlock()

	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}

	prepared := append([]v2.Report(nil), reports...)
	points := make([]Point, 0, len(reports)*20)
	pendingStates := make(map[*reportTrafficState]reportTrafficValues)

	for i, r := range prepared {
		sv, _ := reportTrafficStates.LoadOrStore(r.UUID, &reportTrafficState{})
		state := sv.(*reportTrafficState)
		vals, ok := pendingStates[state]
		if !ok {
			state.mu.Lock()
			vals = state.reportTrafficValues
			state.mu.Unlock()
		}
		if !vals.initialized {
			if p, ok, err := s.LatestBefore(ctx, MetricNetTotalUp, r.UUID, r.UpdatedAt); err != nil {
				logger.Errorf("metricstore", "failed to restore previous upload counter for %s: %v", r.UUID, err)
			} else {
				vals.totalUp, vals.totalUpAt, vals.hasUp = int64(p.Value), p.Timestamp, ok
			}
			if p, ok, err := s.LatestBefore(ctx, MetricNetTotalDown, r.UUID, r.UpdatedAt); err != nil {
				logger.Errorf("metricstore", "failed to restore previous download counter for %s: %v", r.UUID, err)
			} else {
				vals.totalDown, vals.totalDownAt, vals.hasDown = int64(p.Value), p.Timestamp, ok
			}
			vals.initialized = true
			state.mu.Lock()
			state.reportTrafficValues = vals
			state.mu.Unlock()
		}
		if !vals.timestamp.IsZero() && !r.UpdatedAt.After(vals.timestamp) {
			r.UpdatedAt = vals.timestamp.Add(time.Millisecond)
		}
		var upDelta, downDelta int64
		if vals.hasUp && !vals.totalUpAt.IsZero() && r.UpdatedAt.Sub(vals.totalUpAt) <= maxTrafficReportGap {
			upDelta = TrafficCounterDelta(r.Network.TotalUp, vals.totalUp)
		}
		if vals.hasDown && !vals.totalDownAt.IsZero() && r.UpdatedAt.Sub(vals.totalDownAt) <= maxTrafficReportGap {
			downDelta = TrafficCounterDelta(r.Network.TotalDown, vals.totalDown)
		}
		points = append(points, reportMetricPoints(r, upDelta, downDelta)...)
		vals.timestamp = r.UpdatedAt
		vals.hasUp, vals.totalUp, vals.totalUpAt = true, r.Network.TotalUp, r.UpdatedAt
		vals.hasDown, vals.totalDown, vals.totalDownAt = true, r.Network.TotalDown, r.UpdatedAt
		pendingStates[state] = vals
		prepared[i] = r
	}

	if err := s.WriteBatch(ctx, points); err != nil {
		return nil, err
	}
	for state, vals := range pendingStates {
		state.mu.Lock()
		state.reportTrafficValues = vals
		state.mu.Unlock()
	}
	return prepared, nil
}

func writePingRecords(ctx context.Context, recs []models.PingRecord) error {
	s := GetStore()
	if s == nil {
		return fmt.Errorf("metric store not enabled")
	}
	if len(recs) == 0 {
		return nil
	}
	pts := make([]Point, 0, len(recs)*2)
	for _, rec := range recs {
		tags := map[string]string{"task_id": fmt.Sprintf("%d", rec.TaskId)}
		loss := 0.0
		if rec.Value < 0 {
			loss = 1
		}
		pts = append(pts,
			Point{MetricName: MetricPingLatency, EntityID: rec.Client, Timestamp: rec.Time, Value: float64(rec.Value), Tags: tags},
			Point{MetricName: MetricPingLoss, EntityID: rec.Client, Timestamp: rec.Time, Value: loss, Tags: tags},
		)
	}
	return s.WriteBatch(ctx, pts)
}

func reportMetricPoints(r v2.Report, trafficUp, trafficDown int64) []Point {
	eid, ts := r.UUID, r.UpdatedAt
	pts := []Point{
		{MetricName: MetricCPU, EntityID: eid, Timestamp: ts, Value: r.CPU.Usage},
		{MetricName: MetricRAM, EntityID: eid, Timestamp: ts, Value: float64(r.Ram.Used)},
		{MetricName: MetricSwap, EntityID: eid, Timestamp: ts, Value: float64(r.Swap.Used)},
		{MetricName: MetricLoad, EntityID: eid, Timestamp: ts, Value: r.Load.Load1},
		{MetricName: MetricDisk, EntityID: eid, Timestamp: ts, Value: float64(r.Disk.Used)},
		{MetricName: MetricNetIn, EntityID: eid, Timestamp: ts, Value: float64(r.Network.Down)},
		{MetricName: MetricNetOut, EntityID: eid, Timestamp: ts, Value: float64(r.Network.Up)},
		{MetricName: MetricNetTotalUp, EntityID: eid, Timestamp: ts, Value: float64(r.Network.TotalUp)},
		{MetricName: MetricNetTotalDown, EntityID: eid, Timestamp: ts, Value: float64(r.Network.TotalDown)},
		{MetricName: MetricTrafficUp, EntityID: eid, Timestamp: ts, Value: float64(trafficUp)},
		{MetricName: MetricTrafficDown, EntityID: eid, Timestamp: ts, Value: float64(trafficDown)},
		{MetricName: MetricProcess, EntityID: eid, Timestamp: ts, Value: float64(r.Process)},
		{MetricName: MetricConnections, EntityID: eid, Timestamp: ts, Value: float64(r.Connections.TCP)},
		{MetricName: MetricConnectionsUDP, EntityID: eid, Timestamp: ts, Value: float64(r.Connections.UDP)},
	}
	if r.GPU == nil {
		return pts
	}
	pts = append(pts, Point{MetricName: MetricGPU, EntityID: eid, Timestamp: ts, Value: r.GPU.AverageUsage})
	for idx, gpu := range r.GPU.DetailedInfo {
		tags := map[string]string{"device_index": strconv.Itoa(idx), "device_name": gpu.Name}
		pts = append(pts,
			Point{MetricName: MetricGPUMem, EntityID: eid, Timestamp: ts, Value: float64(gpu.MemoryUsed), Tags: tags},
			Point{MetricName: MetricGPUMemTotal, EntityID: eid, Timestamp: ts, Value: float64(gpu.MemoryTotal), Tags: tags},
			Point{MetricName: MetricGPUDeviceUsage, EntityID: eid, Timestamp: ts, Value: gpu.Utilization, Tags: tags},
			Point{MetricName: MetricGPUTemp, EntityID: eid, Timestamp: ts, Value: gpu.Temperature, Tags: tags},
		)
	}
	return pts
}

func TrafficCounterDelta(current, previous int64) int64 {
	if current < 0 || previous < 0 {
		return 0
	}
	if current >= previous {
		return current - previous
	}
	if current > maxResetAwareDelta {
		return 0
	}
	return current
}

func deleteReportTrafficState(entityID string) { reportTrafficStates.Delete(entityID) }

func clearReportTrafficStates() {
	reportTrafficStates.Range(func(key, _ any) bool {
		reportTrafficStates.Delete(key)
		return true
	})
}
