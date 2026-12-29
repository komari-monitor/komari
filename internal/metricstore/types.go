package metricstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

type Driver string

const (
	DriverSQLite     Driver = "sqlite"
	DriverMySQL      Driver = "mysql"
	DriverPostgreSQL Driver = "postgresql"
)

type MetricType string

const (
	TypeGauge   MetricType = "gauge"
	TypeCounter MetricType = "counter"
)

type Order string

const (
	OrderAsc  Order = "asc"
	OrderDesc Order = "desc"
)

type Aggregation string

const (
	AggAvg    Aggregation = "avg"
	AggMin    Aggregation = "min"
	AggMax    Aggregation = "max"
	AggSum    Aggregation = "sum"
	AggCount  Aggregation = "count"
	AggFirst  Aggregation = "first"
	AggLast   Aggregation = "last"
	AggP50    Aggregation = "p50"
	AggP95    Aggregation = "p95"
	AggP99    Aggregation = "p99"
	AggRate   Aggregation = "rate"
	AggStdDev Aggregation = "stddev"
)

type MaintenanceAction string

const (
	MaintenanceVacuum     MaintenanceAction = "vacuum"
	MaintenanceOptimize   MaintenanceAction = "optimize"
	MaintenanceVacuumFull MaintenanceAction = "vacuum_full"
)

var (
	ErrClosed                   = errors.New("metric: store is closed")
	ErrNotFound                 = errors.New("metric: not found")
	ErrAlreadyExists            = errors.New("metric: already exists")
	ErrNoData                   = errors.New("metric: no data")
	ErrInvalidArgument          = errors.New("metric: invalid argument")
	ErrCompactInProgress        = errors.New("metric store compact already in progress")
	ErrStructureUpgradeRequired = errors.New("metric store structure upgrade is required")
	ErrStoreNotInitialized      = errors.New("metric store not initialized")
	ErrStoreBusy                = errors.New("metric store is busy")
)

const (
	MetricCPU            = "cpu.usage"
	MetricGPU            = "gpu.usage"
	MetricGPUDeviceUsage = "gpu.device.usage"
	MetricGPUMem         = "gpu.memory.used"
	MetricGPUMemTotal    = "gpu.memory.total"
	MetricGPUTemp        = "gpu.temperature"
	MetricRAM            = "memory.used"
	MetricSwap           = "swap.used"
	MetricLoad           = "load.average"
	MetricDisk           = "disk.used"
	MetricNetIn          = "net.in.rate"
	MetricNetOut         = "net.out.rate"
	MetricNetTotalUp     = "net.total.up"
	MetricNetTotalDown   = "net.total.down"
	MetricTrafficUp      = "traffic.up"
	MetricTrafficDown    = "traffic.down"
	MetricProcess        = "process.count"
	MetricConnections    = "connections.tcp"
	MetricConnectionsUDP = "connections.udp"
	MetricPingLatency    = "ping.latency_ms"
	MetricPingLoss       = "ping.loss"
)

var (
	loadRecordMetricNames = []string{
		MetricCPU, MetricGPU, MetricRAM, MetricSwap, MetricLoad, MetricDisk, MetricNetIn, MetricNetOut,
		MetricNetTotalUp, MetricNetTotalDown, MetricTrafficUp, MetricTrafficDown,
		MetricProcess, MetricConnections, MetricConnectionsUDP,
	}
	gpuDeviceRecordMetricNames = []string{MetricGPUDeviceUsage, MetricGPUMem, MetricGPUMemTotal, MetricGPUTemp}
	recordMetricNames          = append(append([]string(nil), loadRecordMetricNames...), gpuDeviceRecordMetricNames...)
	pingMetricNames            = []string{MetricPingLatency, MetricPingLoss}
	builtinMetricNames         = append(append([]string(nil), recordMetricNames...), pingMetricNames...)
)

type Definition struct {
	Name          string            `json:"name"`
	Type          MetricType        `json:"type"`
	Unit          string            `json:"unit,omitempty"`
	Description   string            `json:"description,omitempty"`
	RetentionDays int               `json:"retention_days"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

func (d Definition) withDefaults() Definition {
	if d.Type == "" {
		d.Type = TypeGauge
	}
	if d.Metadata == nil {
		d.Metadata = map[string]string{}
	}
	return d
}

func (d Definition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	if len(d.Name) > 191 {
		return fmt.Errorf("%w: metric name exceeds 191 bytes", ErrInvalidArgument)
	}
	if d.Type != TypeGauge && d.Type != TypeCounter {
		return fmt.Errorf("%w: invalid metric type %q", ErrInvalidArgument, d.Type)
	}
	if d.RetentionDays < 0 {
		return fmt.Errorf("%w: retention days cannot be negative", ErrInvalidArgument)
	}
	return nil
}

type SeriesIdentity struct {
	key string
}

func NewSeriesIdentity(entityID string, tags map[string]string) *SeriesIdentity {
	encoded, _ := json.Marshal(struct {
		Entity string
		Tags   map[string]string
	}{entityID, tags})
	return &SeriesIdentity{key: string(encoded)}
}

func (id *SeriesIdentity) Key() string {
	if id == nil {
		return ""
	}
	return id.key
}

type Point struct {
	MetricName     string            `json:"metric_name"`
	EntityID       string            `json:"entity_id"`
	Timestamp      time.Time         `json:"timestamp"`
	Value          float64           `json:"value"`
	Tags           map[string]string `json:"tags,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	SeriesIdentity *SeriesIdentity   `json:"-"`
}

func (p Point) Validate() error {
	if strings.TrimSpace(p.MetricName) == "" {
		return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(p.EntityID) == "" {
		return fmt.Errorf("%w: entity id is required", ErrInvalidArgument)
	}
	if p.Timestamp.IsZero() {
		return fmt.Errorf("%w: timestamp is required", ErrInvalidArgument)
	}
	if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
		return fmt.Errorf("%w: value must be finite", ErrInvalidArgument)
	}
	return nil
}

type Query struct {
	MetricName string
	EntityID   string
	Start      time.Time
	End        time.Time
	Tags       map[string]string
	Limit      int
	Offset     int
	Order      Order
}

func (q Query) Validate() error {
	if strings.TrimSpace(q.MetricName) == "" {
		return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
	}
	if !q.Start.IsZero() && !q.End.IsZero() && q.End.Before(q.Start) {
		return fmt.Errorf("%w: end must not precede start", ErrInvalidArgument)
	}
	if q.Limit < 0 || q.Offset < 0 {
		return fmt.Errorf("%w: limit and offset cannot be negative", ErrInvalidArgument)
	}
	if q.Order != "" && q.Order != OrderAsc && q.Order != OrderDesc {
		return fmt.Errorf("%w: invalid order %q", ErrInvalidArgument, q.Order)
	}
	return validateTagKeys(q.Tags)
}

func (q Query) normalized() Query {
	if q.Order == "" {
		q.Order = OrderAsc
	}
	if !q.Start.IsZero() {
		q.Start = q.Start.UTC()
	}
	if !q.End.IsZero() {
		q.End = q.End.UTC()
	}
	return q
}

type BatchQuery struct {
	MetricNames           []string
	EntityIDs             []string
	Start                 time.Time
	End                   time.Time
	Tags                  map[string]string
	Order                 Order
	OmitTags              bool
	OmitLabels            bool
	IncludeSeriesIdentity bool
}

func (q BatchQuery) Validate() error {
	if len(q.MetricNames) == 0 {
		return fmt.Errorf("%w: at least one metric name is required", ErrInvalidArgument)
	}
	seen := make(map[string]struct{}, len(q.MetricNames))
	for _, name := range q.MetricNames {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("%w: duplicate metric name %q", ErrInvalidArgument, name)
		}
		seen[name] = struct{}{}
	}
	if !q.Start.IsZero() && !q.End.IsZero() && q.End.Before(q.Start) {
		return fmt.Errorf("%w: end must not precede start", ErrInvalidArgument)
	}
	if q.Order != "" && q.Order != OrderAsc && q.Order != OrderDesc {
		return fmt.Errorf("%w: invalid order %q", ErrInvalidArgument, q.Order)
	}
	return validateTagKeys(q.Tags)
}

func (q BatchQuery) normalized() BatchQuery {
	if q.Order == "" {
		q.Order = OrderAsc
	}
	if !q.Start.IsZero() {
		q.Start = q.Start.UTC()
	}
	if !q.End.IsZero() {
		q.End = q.End.UTC()
	}
	return q
}

type AggregatePoint struct {
	// excluded counts failed ping samples omitted from a latency statistic.
	// Count still reports the total number of probes, including failures.
	excluded       int
	distribution   *TDigest          // Successful ping samples, shared by this bucket’s percentile points.
	Bucket         time.Time         `json:"bucket"`
	EntityID       string            `json:"entity_id,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
	Value          float64           `json:"value"`
	Count          int               `json:"count"`
	SeriesIdentity *SeriesIdentity   `json:"-"`
}

// ValidCount is the weight to use when combining bucket statistics.
func (p AggregatePoint) ValidCount() int { return p.Count - p.excluded }

type BatchSeriesSpec struct {
	MetricName     string
	Aggregations   []Aggregation
	Interval       time.Duration
	PreserveSeries bool
	GroupByEntity  bool
}

type BatchSeriesQuery struct {
	Specs                 []BatchSeriesSpec
	EntityIDs             []string
	Start                 time.Time
	End                   time.Time
	Tags                  map[string]string
	Order                 Order
	OmitTags              bool
	CompactDefinitions    bool
	IncludeSeriesIdentity bool
}

type BatchSeriesResult struct {
	Definitions map[string]Definition
	Values      map[string]map[Aggregation][]AggregatePoint
}

func (q BatchSeriesQuery) Validate() error {
	if len(q.Specs) == 0 {
		return fmt.Errorf("%w: at least one series spec is required", ErrInvalidArgument)
	}
	if q.Start.IsZero() || q.End.IsZero() || q.End.Before(q.Start) {
		return fmt.Errorf("%w: valid start and end are required", ErrInvalidArgument)
	}
	if q.Order != "" && q.Order != OrderAsc && q.Order != OrderDesc {
		return fmt.Errorf("%w: invalid order %q", ErrInvalidArgument, q.Order)
	}
	seen := make(map[string]struct{}, len(q.Specs))
	for _, spec := range q.Specs {
		if strings.TrimSpace(spec.MetricName) == "" {
			return fmt.Errorf("%w: metric name is required", ErrInvalidArgument)
		}
		if _, dup := seen[spec.MetricName]; dup {
			return fmt.Errorf("%w: duplicate metric name %q", ErrInvalidArgument, spec.MetricName)
		}
		seen[spec.MetricName] = struct{}{}
		if spec.Interval <= 0 {
			return fmt.Errorf("%w: interval must be positive", ErrInvalidArgument)
		}
		if len(spec.Aggregations) == 0 {
			return fmt.Errorf("%w: at least one aggregation is required", ErrInvalidArgument)
		}
		for _, agg := range spec.Aggregations {
			if err := validateAggregation(agg); err != nil {
				return err
			}
		}
	}
	return validateTagKeys(q.Tags)
}

func (q BatchSeriesQuery) normalized() BatchSeriesQuery {
	if q.Order == "" {
		q.Order = OrderAsc
	}
	q.Start = q.Start.UTC()
	q.End = q.End.UTC()
	return q
}

type RollupTier struct {
	Interval  time.Duration `json:"interval"`
	Retention time.Duration `json:"retention"`
}

type RollupPolicy struct {
	RawRetention time.Duration `json:"raw_retention"`
	Tiers        []RollupTier  `json:"tiers"`
	Compression  float64       `json:"compression"`
}

func (p RollupPolicy) Enabled() bool { return len(p.Tiers) > 0 }

func (p RollupPolicy) compression() float64 {
	if p.Compression <= 1 {
		return defaultTDigestCompression
	}
	return p.Compression
}

func (p RollupPolicy) withMetricRetention(retention time.Duration) RollupPolicy {
	if retention <= 0 || len(p.Tiers) == 0 {
		return p
	}
	out := p
	out.Tiers = make([]RollupTier, 0, len(p.Tiers))
	for i, tier := range p.Tiers {
		if i == len(p.Tiers)-1 {
			tier.Retention = retention
		} else if tier.Retention > retention {
			tier.Retention = retention
		}
		if len(out.Tiers) > 0 && tier.Retention <= out.Tiers[len(out.Tiers)-1].Retention {
			continue
		}
		out.Tiers = append(out.Tiers, tier)
	}
	return out
}

func (p RollupPolicy) Validate() error {
	if len(p.Tiers) == 0 {
		return nil
	}
	if p.RawRetention < 0 {
		return fmt.Errorf("%w: raw retention cannot be negative", ErrInvalidArgument)
	}
	var prev RollupTier
	for i, tr := range p.Tiers {
		if tr.Interval <= 0 || tr.Retention <= 0 {
			return fmt.Errorf("%w: tier %d interval and retention must be positive", ErrInvalidArgument, i)
		}
		if i == 0 && tr.Interval != time.Minute {
			return fmt.Errorf("%w: finest rollup tier must use a one-minute interval", ErrInvalidArgument)
		}
		if i > 0 {
			if tr.Interval <= prev.Interval || tr.Interval%prev.Interval != 0 {
				return fmt.Errorf("%w: tier %d interval must be a larger multiple of tier %d", ErrInvalidArgument, i, i-1)
			}
			if tr.Retention < prev.Retention {
				return fmt.Errorf("%w: tier %d retention must be >= tier %d retention", ErrInvalidArgument, i, i-1)
			}
		}
		prev = tr
	}
	return nil
}

type PersistedRollup struct {
	MetricName string
	EntityID   string
	Tags       map[string]string
	Labels     map[string]string
	Resolution time.Duration
	Bucket     time.Time
	Count      int64
	Sum        float64
	SumSq      float64
	Min        float64
	Max        float64
	FirstValue float64
	FirstTime  time.Time
	LastValue  float64
	LastTime   time.Time
	Digest     []byte
	CreatedAt  time.Time
}

func parsePercentile(agg Aggregation) (float64, bool) {
	s := string(agg)
	if len(s) < 2 || (s[0] != 'p' && s[0] != 'P') {
		return 0, false
	}
	pct, err := strconv.ParseFloat(s[1:], 64)
	if err != nil || pct <= 0 || pct >= 100 {
		return 0, false
	}
	return pct / 100, true
}

func isPercentile(agg Aggregation) bool {
	_, ok := parsePercentile(agg)
	return ok
}

func validateAggregation(agg Aggregation) error {
	switch agg {
	case AggAvg, AggMin, AggMax, AggSum, AggCount, AggFirst, AggLast, AggRate, AggStdDev:
		return nil
	default:
		if isPercentile(agg) {
			return nil
		}
		return fmt.Errorf("%w: unsupported aggregation %q", ErrInvalidArgument, agg)
	}
}

func validateTagKeys(tags map[string]string) error {
	for k := range tags {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("%w: tag key cannot be empty", ErrInvalidArgument)
		}
		if strings.ContainsRune(k, '\x00') {
			return fmt.Errorf("%w: tag key %q cannot contain null byte", ErrInvalidArgument, k)
		}
	}
	return nil
}

var standardQueryIntervals = [...]time.Duration{
	time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second,
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour,
}

func FloorStandardInterval(interval time.Duration) time.Duration {
	selected := standardQueryIntervals[0]
	for _, candidate := range standardQueryIntervals {
		if candidate > interval {
			break
		}
		selected = candidate
	}
	return selected
}

func CeilStandardInterval(interval time.Duration) time.Duration {
	for _, candidate := range standardQueryIntervals {
		if candidate >= interval {
			return candidate
		}
	}
	day := standardQueryIntervals[len(standardQueryIntervals)-1]
	return ((interval-1)/day + 1) * day
}

func DownsampleInterval(rangeDuration time.Duration, maxPoints int, roundUp bool) time.Duration {
	if maxPoints < 1 {
		maxPoints = 1
	}
	points := time.Duration(maxPoints)
	interval := (rangeDuration + points - 1) / points
	if interval < time.Second {
		return time.Second
	}
	if roundUp {
		return CeilStandardInterval(interval)
	}
	return FloorStandardInterval(interval)
}

const (
	emptyTagsHash = "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	emptyTagsJSON = "{}"
)

func encodeMap(m map[string]string) (string, error) {
	if len(m) == 0 {
		return emptyTagsJSON, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeMap(v any) (map[string]string, error) {
	switch x := v.(type) {
	case nil:
		return map[string]string{}, nil
	case string:
		return decodeMapString(x)
	case []byte:
		return decodeMapString(string(x))
	default:
		return nil, fmt.Errorf("unsupported json value type %T", v)
	}
}

func decodeMapString(s string) (map[string]string, error) {
	if s == "" || s == emptyTagsJSON {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}

func rawJSONToString(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return emptyTagsJSON, nil
	case string:
		if x == "" {
			return emptyTagsJSON, nil
		}
		return x, nil
	case []byte:
		if len(x) == 0 {
			return emptyTagsJSON, nil
		}
		return string(x), nil
	default:
		return "", fmt.Errorf("unsupported JSON column type %T", v)
	}
}

func tagsFingerprint(m map[string]string) (hash, canonical string, err error) {
	if len(m) == 0 {
		return emptyTagsHash, emptyTagsJSON, nil
	}
	canonical, err = encodeMap(m)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), canonical, nil
}

func sortedKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func timeMillis(t time.Time) int64  { return t.UTC().UnixMilli() }
func fromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func bucketStartMillis(ts, size int64) int64 {
	if size <= 0 {
		return ts
	}
	q := ts / size
	if ts < 0 && ts%size != 0 {
		q--
	}
	return q * size
}

func normalizeBucketMillis(bucket int64) int64 {
	if bucket > 10_000_000_000_000 || bucket < -10_000_000_000_000 {
		return bucket / int64(time.Millisecond)
	}
	return bucket
}

// LoadProjection is the field subset selected by a load_type RPC request.
type LoadProjection struct {
	Cpu            *float32 `json:"cpu,omitempty"`
	Gpu            *float32 `json:"gpu,omitempty"`
	Ram            *int64   `json:"ram,omitempty"`
	RamTotal       *int64   `json:"ram_total,omitempty"`
	Swap           *int64   `json:"swap,omitempty"`
	SwapTotal      *int64   `json:"swap_total,omitempty"`
	Load           *float32 `json:"load,omitempty"`
	Temp           *float32 `json:"temp,omitempty"`
	Disk           *int64   `json:"disk,omitempty"`
	DiskTotal      *int64   `json:"disk_total,omitempty"`
	NetIn          *int64   `json:"net_in,omitempty"`
	NetOut         *int64   `json:"net_out,omitempty"`
	NetTotalUp     *int64   `json:"net_total_up,omitempty"`
	NetTotalDown   *int64   `json:"net_total_down,omitempty"`
	Process        *int     `json:"process,omitempty"`
	Connections    *int     `json:"connections,omitempty"`
	ConnectionsUdp *int     `json:"connections_udp,omitempty"`
}

func LoadTypeMetricNames(loadType string) []string {
	var names []string
	switch loadType {
	case "cpu":
		return []string{MetricCPU}
	case "gpu":
		names = []string{MetricGPU}
	case "ram":
		names = []string{MetricRAM}
	case "swap":
		names = []string{MetricSwap}
	case "load":
		names = []string{MetricLoad}
	case "disk":
		names = []string{MetricDisk}
	case "network":
		names = []string{MetricNetIn, MetricNetOut, MetricNetTotalUp, MetricNetTotalDown}
	case "process":
		names = []string{MetricProcess}
	case "connections":
		names = []string{MetricConnections, MetricConnectionsUDP}
	default:
		return nil
	}
	return append(names, MetricCPU)
}

func ProjectLoad(r models.Record, loadType string) LoadProjection {
	var p LoadProjection
	switch loadType {
	case "gpu":
		p.Gpu = ptr(r.Gpu)
	case "ram":
		p.Ram, p.RamTotal = ptr(r.Ram), ptr(r.RamTotal)
	case "swap":
		p.Swap, p.SwapTotal = ptr(r.Swap), ptr(r.SwapTotal)
	case "load":
		p.Load = ptr(r.Load)
	case "temp":
		p.Temp = ptr(r.Temp)
	case "disk":
		p.Disk, p.DiskTotal = ptr(r.Disk), ptr(r.DiskTotal)
	case "network":
		p.NetIn, p.NetOut = ptr(r.NetIn), ptr(r.NetOut)
		p.NetTotalUp, p.NetTotalDown = ptr(r.NetTotalUp), ptr(r.NetTotalDown)
	case "process":
		p.Process = ptr(r.Process)
	case "connections":
		p.Connections, p.ConnectionsUdp = ptr(r.Connections), ptr(r.ConnectionsUdp)
	default:
		p.Cpu = ptr(r.Cpu)
	}
	return p
}

func ptr[T any](v T) *T { return &v }
