package trafficledger

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

const (
	ModeAgent        = models.TrafficCycleModeAgent
	ModeMonthly      = models.TrafficCycleModeMonthly
	ModeFixedDays    = models.TrafficCycleModeFixedDays
	ModeManual       = models.TrafficCycleModeManual
	DefaultResetTime = "00:00:00"
)

var locationCache sync.Map // map[string]*time.Location

// CycleConfig describes how a client's server-side traffic cycle is bounded.
type CycleConfig struct {
	Mode         string     `json:"mode"`
	ResetDay     int        `json:"reset_day"`
	ResetTime    string     `json:"reset_time"`
	IntervalDays int        `json:"interval_days"`
	AnchorAt     *time.Time `json:"anchor_at"`
	Timezone     string     `json:"timezone"`
}

func DefaultCycleConfig() CycleConfig {
	return CycleConfig{Mode: ModeAgent, ResetDay: 1, ResetTime: DefaultResetTime, IntervalDays: 30}
}

// NormalizeResetTime trims value and defaults empty strings to 00:00:00.
func NormalizeResetTime(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultResetTime
	}
	return value
}

// ParseResetTime parses a strict HH:mm:ss string (00:00:00 - 23:59:59).
// Empty strings default to 00:00:00.
func ParseResetTime(value string) (hour, minute, sec int, canonical string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, 0, DefaultResetTime, nil
	}
	if len(value) != 8 || value[2] != ':' || value[5] != ':' {
		return 0, 0, 0, "", fmt.Errorf("reset_time must be in HH:mm:ss format")
	}
	for i := 0; i < len(value); i++ {
		if i == 2 || i == 5 {
			continue
		}
		if value[i] < '0' || value[i] > '9' {
			return 0, 0, 0, "", fmt.Errorf("reset_time must be in HH:mm:ss format")
		}
	}
	hour = int(value[0]-'0')*10 + int(value[1]-'0')
	minute = int(value[3]-'0')*10 + int(value[4]-'0')
	sec = int(value[6]-'0')*10 + int(value[7]-'0')
	if hour > 23 || minute > 59 || sec > 59 {
		return 0, 0, 0, "", fmt.Errorf("reset_time must be between 00:00:00 and 23:59:59")
	}
	return hour, minute, sec, value, nil
}

func loadLocationCached(zone string) (*time.Location, error) {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return time.Local, nil
	}
	if cached, ok := locationCache.Load(zone); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, err
	}
	locationCache.Store(zone, loc)
	return loc, nil
}

// ResolveLocation resolves a node's effective timezone, falling back to
// defaultTimezone and then time.Local.
func ResolveLocation(nodeTimezone, defaultTimezone string) (*time.Location, error) {
	zone := strings.TrimSpace(nodeTimezone)
	if zone == "" {
		zone = strings.TrimSpace(defaultTimezone)
	}
	loc, err := loadLocationCached(zone)
	if err != nil {
		return nil, fmt.Errorf("invalid traffic timezone %q: %w", zone, err)
	}
	return loc, nil
}

// Bounds keep calendar arithmetic inside the ±292-year range of
// time.Duration so calendarDayDifference never saturates into a permanently
// expired cycle window.
const (
	maxIntervalDays = 3660
	minAnchorYear   = 1970
	maxAnchorYear   = 2100
)

func ValidateCycleConfig(cfg CycleConfig) error {
	if cfg.ResetDay < 1 || cfg.ResetDay > 31 {
		return fmt.Errorf("reset_day must be between 1 and 31")
	}
	if _, _, _, _, err := ParseResetTime(cfg.ResetTime); err != nil {
		return err
	}
	if cfg.IntervalDays < 1 {
		return fmt.Errorf("interval_days must be at least 1")
	}
	if cfg.IntervalDays > maxIntervalDays {
		return fmt.Errorf("interval_days must be at most %d", maxIntervalDays)
	}
	switch cfg.Mode {
	case ModeAgent, ModeMonthly, ModeManual:
	case ModeFixedDays:
		if cfg.AnchorAt == nil || cfg.AnchorAt.IsZero() {
			return fmt.Errorf("anchor_at is required for fixed_days mode")
		}
		if year := cfg.AnchorAt.Year(); year < minAnchorYear || year > maxAnchorYear {
			return fmt.Errorf("anchor_at year must be between %d and %d", minAnchorYear, maxAnchorYear)
		}
	default:
		return fmt.Errorf("unsupported traffic cycle mode %q", cfg.Mode)
	}
	if strings.TrimSpace(cfg.Timezone) != "" {
		if _, err := loadLocationCached(cfg.Timezone); err != nil {
			return fmt.Errorf("invalid traffic timezone %q: %w", cfg.Timezone, err)
		}
	}
	return nil
}

// CycleBounds returns the half-open cycle [start, end) containing at using
// cfg.Timezone (or time.Local when empty). Agent and manual modes return nil.
func CycleBounds(cfg CycleConfig, at time.Time) (start, end *time.Time, err error) {
	return cycleBoundsWithDefault(cfg, "", at)
}

func cycleBoundsWithDefault(cfg CycleConfig, defaultTimezone string, at time.Time) (start, end *time.Time, err error) {
	if err := ValidateCycleConfig(cfg); err != nil {
		return nil, nil, err
	}
	if at.IsZero() {
		return nil, nil, fmt.Errorf("cycle time is required")
	}
	if cfg.Mode == ModeAgent || cfg.Mode == ModeManual {
		return nil, nil, nil
	}
	loc, err := ResolveLocation(cfg.Timezone, defaultTimezone)
	if err != nil {
		return nil, nil, err
	}
	localAt := at.In(loc)

	var cycleStart, cycleEnd time.Time
	switch cfg.Mode {
	case ModeMonthly:
		hour, minute, sec, _, err := ParseResetTime(cfg.ResetTime)
		if err != nil {
			return nil, nil, err
		}
		cycleStart = monthlyBoundary(localAt.Year(), localAt.Month(), cfg.ResetDay, hour, minute, sec, loc)
		if localAt.Before(cycleStart) {
			cycleStart = monthlyBoundary(localAt.Year(), localAt.Month()-1, cfg.ResetDay, hour, minute, sec, loc)
		}
		cycleEnd = monthlyBoundary(cycleStart.Year(), cycleStart.Month()+1, cfg.ResetDay, hour, minute, sec, loc)
	case ModeFixedDays:
		anchor := cfg.AnchorAt.In(loc)
		days := calendarDayDifference(anchor, localAt)
		period := floorDiv(days, cfg.IntervalDays)
		cycleStart = anchor.AddDate(0, 0, period*cfg.IntervalDays)
		if cycleStart.After(localAt) {
			cycleStart = cycleStart.AddDate(0, 0, -cfg.IntervalDays)
		}
		cycleEnd = cycleStart.AddDate(0, 0, cfg.IntervalDays)
	}
	startUTC, endUTC := cycleStart.UTC(), cycleEnd.UTC()
	return &startUTC, &endUTC, nil
}

func monthlyBoundary(year int, month time.Month, day, hour, minute, sec int, loc *time.Location) time.Time {
	first := time.Date(year, month, 1, 0, 0, 0, 0, loc)
	lastDay := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(day, lastDay), hour, minute, sec, 0, loc)
}

func calendarDayDifference(anchor, at time.Time) int {
	anchorDay := time.Date(anchor.Year(), anchor.Month(), anchor.Day(), 0, 0, 0, 0, time.UTC)
	atDay := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	return int(atDay.Sub(anchorDay) / (24 * time.Hour))
}

func floorDiv(value, divisor int) int {
	q, r := value/divisor, value%divisor
	if r < 0 {
		q--
	}
	return q
}
