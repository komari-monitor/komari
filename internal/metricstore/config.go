package metricstore

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultRollupRawRetention = 10 * time.Minute
	DefaultRollupFinestTier   = time.Minute
	defaultRollupPointLimit   = 600

	defaultRollupMinuteRetentionMinutes     = defaultRollupPointLimit
	defaultRollupFiveMinuteRetentionMinutes = 5 * defaultRollupPointLimit
	defaultRollupHourRetentionHours         = defaultRollupPointLimit
	defaultRollupDayRetentionDays           = 100 * 365
)

type MetricStoreConfig struct {
	Driver                           string `json:"metric_db_driver" default:"sqlite"`
	DSN                              string `json:"metric_db_dsn" default:"./data/metrics.db"`
	TablePrefix                      string `json:"metric_table_prefix" default:"metric_"`
	MaxOpenConns                     int    `json:"metric_max_open_conns" default:"25"`
	MaxIdleConns                     int    `json:"metric_max_idle_conns" default:"5"`
	RollupMinuteRetentionMinutes     int    `json:"metric_rollup_minute_retention_minutes" default:"600"`
	RollupFiveMinuteRetentionMinutes int    `json:"metric_rollup_five_minute_retention_minutes" default:"3000"`
	RollupHourRetentionHours         int    `json:"metric_rollup_hour_retention_hours" default:"600"`
}

const (
	MetricDBDriverKey                         = "metric_db_driver"
	MetricDBDSNKey                            = "metric_db_dsn"
	MetricTablePrefixKey                      = "metric_table_prefix"
	MetricMaxOpenConnsKey                     = "metric_max_open_conns"
	MetricMaxIdleConnsKey                     = "metric_max_idle_conns"
	MetricRollupMinuteRetentionMinutesKey     = "metric_rollup_minute_retention_minutes"
	MetricRollupFiveMinuteRetentionMinutesKey = "metric_rollup_five_minute_retention_minutes"
	MetricRollupHourRetentionHoursKey         = "metric_rollup_hour_retention_hours"
	MigrationTargetKey                        = "metric_migration_target"
)

type StoreConfig struct {
	Driver                  Driver
	DSN                     string
	DB                      *sql.DB
	TablePrefix             string
	AutoMigrate             bool
	MaxOpenConns            int
	MaxIdleConns            int
	ConnMaxLifetime         time.Duration
	ConnectTimeout          time.Duration
	BusyTimeout             time.Duration
	CacheSizeKB             int
	WALAutoCheckpoint       int
	JournalSizeLimitBytes   int64
	ReadPoolSize            int
	ReadPoolCacheSizeKB     int
	ReadPoolConnMaxIdleTime time.Duration
	RollupPolicy            RollupPolicy
}

func DefaultStoreConfig(driver Driver, dsn string) StoreConfig {
	cfg := StoreConfig{
		Driver:                driver,
		DSN:                   dsn,
		TablePrefix:           "metric_",
		AutoMigrate:           true,
		MaxOpenConns:          25,
		MaxIdleConns:          5,
		ConnMaxLifetime:       time.Hour,
		ConnectTimeout:        10 * time.Second,
		BusyTimeout:           5 * time.Second,
		CacheSizeKB:           16 * 1024,
		WALAutoCheckpoint:     4000,
		JournalSizeLimitBytes: 4 * 1024 * 1024,
		RollupPolicy:          defaultRollupPolicy(),
	}
	if driver == DriverSQLite {
		if cfg.DSN == "" {
			cfg.DSN = "file:metric?mode=memory&cache=shared"
		}
		cfg.MaxOpenConns = 1
		cfg.MaxIdleConns = 1
		cfg.ConnMaxLifetime = 0
	}
	return cfg
}

func (c StoreConfig) Validate() error {
	switch c.Driver {
	case DriverSQLite, DriverMySQL, DriverPostgreSQL:
	default:
		return fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, c.Driver)
	}
	if c.DB == nil && strings.TrimSpace(c.DSN) == "" {
		return fmt.Errorf("%w: dsn is required when db is not supplied", ErrInvalidArgument)
	}
	if c.TablePrefix == "" {
		return fmt.Errorf("%w: table prefix cannot be empty", ErrInvalidArgument)
	}
	for _, r := range c.TablePrefix {
		if !(r == '_' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return fmt.Errorf("%w: table prefix must contain only letters, digits, and underscores", ErrInvalidArgument)
		}
	}
	if c.Driver == DriverMySQL && len(c.TablePrefix) > 35 {
		return fmt.Errorf("%w: table prefix is too long for MySQL identifiers", ErrInvalidArgument)
	}
	if c.Driver == DriverPostgreSQL && len(c.TablePrefix) > 34 {
		return fmt.Errorf("%w: table prefix is too long for PostgreSQL identifiers", ErrInvalidArgument)
	}
	return c.RollupPolicy.Validate()
}

func (c StoreConfig) sqlDriverName() string {
	switch c.Driver {
	case DriverSQLite:
		return "sqlite3"
	case DriverMySQL:
		return "mysql"
	case DriverPostgreSQL:
		return "pgx"
	default:
		return string(c.Driver)
	}
}

func defaultRollupPolicy() RollupPolicy {
	return rollupPolicyFromDurations(
		defaultRollupMinuteRetentionMinutes*time.Minute,
		defaultRollupFiveMinuteRetentionMinutes*time.Minute,
		defaultRollupHourRetentionHours*time.Hour,
	)
}

func rollupPolicyFromDurations(minuteRetention, fiveMinuteRetention, hourRetention time.Duration) RollupPolicy {
	return RollupPolicy{
		RawRetention: DefaultRollupRawRetention,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: minuteRetention},
			{Interval: 5 * time.Minute, Retention: fiveMinuteRetention},
			{Interval: time.Hour, Retention: hourRetention},
			{Interval: 24 * time.Hour, Retention: time.Duration(defaultRollupDayRetentionDays) * 24 * time.Hour},
		},
		Compression: 30,
	}
}

func rollupPolicyFromConfig(cfg *MetricStoreConfig) (RollupPolicy, error) {
	vals := [3]int{cfg.RollupMinuteRetentionMinutes, cfg.RollupFiveMinuteRetentionMinutes, cfg.RollupHourRetentionHours}
	defaults := [3]int{defaultRollupMinuteRetentionMinutes, defaultRollupFiveMinuteRetentionMinutes, defaultRollupHourRetentionHours}
	units := [3]time.Duration{time.Minute, time.Minute, time.Hour}
	var durs [3]time.Duration
	for i := range vals {
		v := vals[i]
		if v == 0 {
			v = defaults[i]
		}
		if v < 0 {
			return RollupPolicy{}, fmt.Errorf("metric rollup retention values must be positive integers")
		}
		maxVal := int64((time.Duration(1<<63 - 1)) / units[i])
		if int64(v) > maxVal {
			return RollupPolicy{}, fmt.Errorf("metric rollup retention value must be a positive duration")
		}
		durs[i] = time.Duration(v) * units[i]
	}
	policy := rollupPolicyFromDurations(durs[0], durs[1], durs[2])
	if err := policy.Validate(); err != nil {
		return RollupPolicy{}, fmt.Errorf("invalid metric rollup retention policy: %w", err)
	}
	return policy, nil
}

func buildStoreConfig(cfg *MetricStoreConfig, autoMigrate bool) (StoreConfig, error) {
	driver := ResolveDriverFromConfig(cfg.Driver, cfg.DSN)
	prefix := cfg.TablePrefix
	if prefix == "" {
		prefix = "metric_"
	}
	policy, err := rollupPolicyFromConfig(cfg)
	if err != nil {
		return StoreConfig{}, err
	}

	dsn := cfg.DSN
	if driver == DriverSQLite {
		if dsn == "" || dsn == "./data/metrics.db" {
			dsn = "file:./data/metrics.db?mode=rwc&_txlock=immediate"
		} else {
			dsn = stripSharedCache(dsn)
		}
	}

	sc := DefaultStoreConfig(driver, dsn)
	sc.TablePrefix = prefix
	sc.AutoMigrate = autoMigrate
	sc.RollupPolicy = policy
	if driver == DriverSQLite {
		sc.MaxOpenConns = 1
		sc.MaxIdleConns = 1
		sc.CacheSizeKB = 4 * 1024
		sc.ReadPoolSize = 2
		sc.ReadPoolCacheSizeKB = 2 * 1024
		sc.ReadPoolConnMaxIdleTime = 3 * time.Minute
	} else {
		sc.MaxOpenConns = cfg.MaxOpenConns
		sc.MaxIdleConns = cfg.MaxIdleConns
	}
	return sc, nil
}

func prepareSQLiteConfig(cfg StoreConfig) (StoreConfig, error) {
	if cfg.BusyTimeout == 0 {
		cfg.BusyTimeout = 5 * time.Second
	}
	if cfg.CacheSizeKB == 0 {
		cfg.CacheSizeKB = 16 * 1024
	}
	if cfg.WALAutoCheckpoint == 0 {
		cfg.WALAutoCheckpoint = 4000
	}
	if cfg.JournalSizeLimitBytes == 0 {
		cfg.JournalSizeLimitBytes = 4 * 1024 * 1024
	}
	if cfg.DB == nil {
		path := sqliteFilePath(cfg.DSN)
		if path != "" && path != ":memory:" && !strings.Contains(cfg.DSN, "mode=memory") {
			if dir := filepath.Dir(filepath.FromSlash(path)); dir != "." && dir != "" {
				if err := os.MkdirAll(dir, 0755); err != nil {
					return cfg, err
				}
			}
		}
		ms := int((cfg.BusyTimeout + time.Millisecond - 1) / time.Millisecond)
		cfg.DSN = appendSQLiteDSNParam(cfg.DSN, "_busy_timeout", fmt.Sprintf("%d", ms))
		cfg.DSN = appendSQLiteDSNParam(cfg.DSN, "_foreign_keys", "on")
	}
	return cfg, nil
}

func sqliteFilePath(dsn string) string {
	path := strings.TrimPrefix(dsn, "file:")
	if idx := strings.Index(path, "?"); idx >= 0 {
		path = path[:idx]
	}
	return path
}

func isMemoryDSN(dsn string) bool {
	return strings.Contains(dsn, "mode=memory") || sqliteFilePath(dsn) == ":memory:"
}

func appendSQLiteDSNParam(dsn, key, value string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + url.QueryEscape(key) + "=" + url.QueryEscape(value)
}

func targetFingerprint(cfg *MetricStoreConfig) string {
	return fmt.Sprintf("%s|%s", ResolveDriverFromConfig(cfg.Driver, cfg.DSN), strings.TrimSpace(cfg.DSN))
}

func connectionFingerprint(cfg *MetricStoreConfig) string {
	driver := ResolveDriverFromConfig(cfg.Driver, cfg.DSN)
	dsn := strings.TrimSpace(cfg.DSN)
	prefix := cfg.TablePrefix
	if prefix == "" {
		prefix = "metric_"
	}
	if driver == DriverSQLite {
		return fmt.Sprintf("%s|%s|%s", driver, dsn, prefix)
	}
	return fmt.Sprintf("%s|%s|%s|%d|%d", driver, dsn, prefix, cfg.MaxOpenConns, cfg.MaxIdleConns)
}

func ResolveDriverFromConfig(configuredDriver, dsn string) Driver {
	if driver, ok := InferDriverFromDSN(dsn); ok {
		return driver
	}
	switch driver := Driver(strings.ToLower(strings.TrimSpace(configuredDriver))); driver {
	case DriverSQLite, DriverMySQL, DriverPostgreSQL:
		return driver
	default:
		return DriverSQLite
	}
}

func InferDriverFromDSN(dsn string) (Driver, bool) {
	raw := strings.TrimSpace(dsn)
	if raw == "" {
		return DriverSQLite, true
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://"):
		return DriverPostgreSQL, true
	case raw == ":memory:" || strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "sqlite://") || strings.HasPrefix(lower, "sqlite3://"):
		return DriverSQLite, true
	case strings.HasPrefix(lower, "mysql://"):
		return DriverMySQL, true
	case looksLikePostgreSQLKV(lower):
		return DriverPostgreSQL, true
	case !strings.Contains(lower, "://") && !strings.Contains(lower, " ") &&
		(strings.Contains(lower, "@tcp(") || strings.Contains(lower, "@unix(") || strings.Contains(lower, "@/") || (strings.Contains(lower, "@") && strings.Contains(lower, "/"))):
		return DriverMySQL, true
	default:
		path := lower
		if idx := strings.IndexAny(path, "?"); idx >= 0 {
			path = path[:idx]
		}
		if strings.HasSuffix(path, ".db") || strings.HasSuffix(path, ".sqlite") || strings.HasSuffix(path, ".sqlite3") {
			return DriverSQLite, true
		}
		return "", false
	}
}

func looksLikePostgreSQLKV(lower string) bool {
	if !strings.Contains(lower, "=") || strings.Contains(lower, "://") {
		return false
	}
	if strings.Contains(lower, "dbname=") {
		return true
	}
	matched := 0
	for _, key := range []string{"host=", "user=", "password=", "port=", "sslmode="} {
		if strings.Contains(lower, key) {
			matched++
		}
	}
	return matched >= 2
}

func stripSharedCache(dsn string) string {
	idx := strings.Index(dsn, "?")
	if idx < 0 || !strings.Contains(dsn, "cache=shared") {
		return dsn
	}
	parts := strings.Split(dsn[idx+1:], "&")
	kept := parts[:0]
	for _, p := range parts {
		if p != "cache=shared" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return dsn[:idx]
	}
	return dsn[:idx] + "?" + strings.Join(kept, "&")
}

var (
	metricCredentialPattern    = regexp.MustCompile(`(?i)\b(password|passwd)\s*=\s*('[^']*'|"[^"]*"|[^\s,;)&]+)`)
	metricURLCredentialPattern = regexp.MustCompile(`(?i)([a-z0-9_.-]+):([^@\s]+)@`)
)

func RedactConnectionError(message, dsn string) string {
	message = strings.TrimSpace(message)
	if dsn != "" {
		message = strings.ReplaceAll(message, dsn, "[redacted]")
	}
	message = metricCredentialPattern.ReplaceAllString(message, "$1=[redacted]")
	return metricURLCredentialPattern.ReplaceAllString(message, "$1:[redacted]@")
}

func maskDSN(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return ""
	}
	if strings.Contains(dsn, "password=") {
		parts := strings.Fields(dsn)
		for i, p := range parts {
			if strings.HasPrefix(strings.ToLower(p), "password=") {
				parts[i] = "password=***"
			}
		}
		return strings.Join(parts, " ")
	}
	if at := strings.LastIndex(dsn, "@"); at > 0 {
		head := dsn[:at]
		if colon := strings.LastIndex(head, ":"); colon >= 0 {
			return head[:colon] + ":***" + dsn[at:]
		}
	}
	return dsn
}
