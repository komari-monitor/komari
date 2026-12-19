package notifier

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	messageevent "github.com/komari-monitor/komari/database/models/messageEvent"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/trafficledger"
	"github.com/komari-monitor/komari/internal/ttlcache"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/komari-monitor/komari/utils/messageSender"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
	"gorm.io/gorm"
)

// trafficCache 按客户端和流量周期记录已触发的阈值步进，避免重复提醒。
const defaultAlertTTL = 30 * 24 * time.Hour

var trafficCache = ttlcache.New[string, int](defaultAlertTTL)
var trafficAlertMu sync.Mutex

type savedTrafficAlert struct {
	Cycle     string `json:"cycle"`
	Step      int    `json:"step"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// RestoreTrafficAlerts runs once before the scheduler starts. The column is
// read-only on Client so ordinary node edits cannot overwrite the marker.
func RestoreTrafficAlerts() error {
	return restoreTrafficAlerts(dbcore.GetDBInstance(), time.Now())
}

func restoreTrafficAlerts(db *gorm.DB, now time.Time) error {
	trafficAlertMu.Lock()
	defer trafficAlertMu.Unlock()
	var rows []models.Client
	if err := db.Select("uuid", "traffic_alert_state").Where("traffic_alert_state IS NOT NULL AND traffic_alert_state != ''").Find(&rows).Error; err != nil {
		return err
	}
	trafficCache.Flush()
	for _, row := range rows {
		var a savedTrafficAlert
		if json.Unmarshal([]byte(row.TrafficAlertState), &a) != nil || a.Step <= 0 || a.Cycle == "" {
			continue
		}
		ttl := ttlcache.NoExpiration
		if a.ExpiresAt > 0 {
			ttl = time.UnixMilli(a.ExpiresAt).Sub(now)
			if ttl <= 0 {
				continue
			}
		}
		trafficCache.Set(trafficAlertCacheKey(row.UUID, a.Cycle), a.Step, ttl)
	}
	return nil
}

// The client row owns its marker, so deletion needs no separate cleanup.
// Only transitions write to SQLite, never periodic checks at the same step.
func saveTrafficAlert(db *gorm.DB, uuid, cycle string, step int, ttl time.Duration) error {
	if db == nil {
		return nil
	}
	var value any
	if step > 0 {
		if ttl == ttlcache.DefaultExpiration {
			ttl = defaultAlertTTL
		}
		marker := savedTrafficAlert{Cycle: cycle, Step: step}
		if ttl > 0 {
			marker.ExpiresAt = time.Now().Add(ttl).UnixMilli()
		}
		encoded, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		value = string(encoded)
	}
	return db.Table("clients").Where("uuid = ?", uuid).UpdateColumn("traffic_alert_state", value).Error
}

func setTrafficAlertLocked(uuid, cycle string, step int, ttl time.Duration) {
	key := trafficAlertCacheKey(uuid, cycle)
	if step <= 0 {
		trafficCache.Delete(key)
	} else {
		trafficCache.Set(key, step, ttl)
	}
	if err := saveTrafficAlert(dbcore.GetDBInstanceIfInitialized(), uuid, cycle, step, ttl); err != nil {
		logger.Errorf("notifier", "persist traffic alert for %s: %v", uuid, err)
	}
}

func advanceTrafficAlert(uuid, cycle string, step int, ttl time.Duration) bool {
	trafficAlertMu.Lock()
	defer trafficAlertMu.Unlock()
	last, _ := trafficCache.Get(trafficAlertCacheKey(uuid, cycle))
	if step == last {
		return false
	}
	if step <= 0 {
		setTrafficAlertLocked(uuid, cycle, 0, ttl)
		return false
	}
	// Reserve this step while delivery is in flight. A restart should only
	// restore alerts that were actually delivered or explicitly suppressed.
	trafficCache.Set(trafficAlertCacheKey(uuid, cycle), step, ttl)
	return true
}

func finishTrafficAlert(db *gorm.DB, uuid, cycle string, step int, ttl time.Duration, delivered bool) {
	trafficAlertMu.Lock()
	defer trafficAlertMu.Unlock()
	key := trafficAlertCacheKey(uuid, cycle)
	if recorded, ok := trafficCache.Get(key); !ok || recorded != step {
		return // reset or recalibrated while the sender was running
	}
	if !delivered {
		trafficCache.Delete(key)
		return
	}
	if err := saveTrafficAlert(db, uuid, cycle, step, ttl); err != nil {
		logger.Errorf("notifier", "persist traffic alert for %s: %v", uuid, err)
	}
}

// CheckTraffic 检查各客户端流量使用情况，并在达到阈值和每 +5% 时提醒一次；
// 由外部调度器每分钟调用一次。
func CheckTraffic() {
	reports := agent_runtime.GetLatestReport()
	if len(reports) == 0 {
		return
	}
	startThreshold, err := config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	if err != nil {
		logger.Error("notifier", "failed to get traffic limit percentage", "error", err)
	}
	if startThreshold <= 0 {
		return
	}

	enabled, _ := config.GetAs[bool](config.NotificationEnabledKey, false)
	method, _ := config.GetAs[string](config.NotificationMethodKey, "none")
	if !enabled || method == "" || method == "none" {
		return
	}

	allClients, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return
	}

	for _, c := range allClients {
		if c.TrafficLimit <= 0 {
			continue
		}
		r, ok := reports[c.UUID]
		if !ok {
			continue
		}

		traffic := trafficledger.ResolveDisplay(c.UUID, r.Network.TotalUp, r.Network.TotalDown)
		used := computeUsedByType(strings.ToLower(c.TrafficLimitType), traffic.Up, traffic.Down)
		curStep, _ := trafficAlertStep(used, c.TrafficLimit, startThreshold)
		cycle := trafficCycleKey(traffic)
		ttl := trafficAlertTTL(traffic.Mode, traffic.CycleEndAt)
		if advanceTrafficAlert(c.UUID, cycle, curStep, ttl) {
			msg := fmt.Sprintf("used %d%% (%s / %s), type=%s", curStep, humanBytes(used), humanBytes(c.TrafficLimit), strings.ToLower(c.TrafficLimitType))
			err := messageSender.SendNotification(models.EventMessage{
				Event:   messageevent.Traffic,
				Clients: []models.Client{c},
				Time:    time.Now().UTC(),
				Emoji:   "⚠️",
				Message: msg,
			})
			finishTrafficAlert(dbcore.GetDBInstance(), c.UUID, cycle, curStep, ttl, err == nil)
		}
	}
}

// SyncTrafficAlertForClient records the client's current alert step so an
// explicit calibration with alert suppression does not trigger a notification.
func SyncTrafficAlertForClient(c models.Client, traffic trafficledger.DisplayTraffic) {
	if c.UUID == "" || c.TrafficLimit <= 0 {
		return
	}
	startThreshold, _ := config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	syncTrafficAlertForClientWithThreshold(c, traffic, startThreshold)
}

func syncTrafficAlertForClientWithThreshold(c models.Client, traffic trafficledger.DisplayTraffic, startThreshold float64) {
	if c.UUID == "" || c.TrafficLimit <= 0 || startThreshold <= 0 {
		return
	}
	used := computeUsedByType(strings.ToLower(c.TrafficLimitType), traffic.Up, traffic.Down)
	step, _ := trafficAlertStep(used, c.TrafficLimit, startThreshold)
	SyncTrafficAlertStep(c.UUID, trafficCycleKey(traffic), step, trafficAlertTTL(traffic.Mode, traffic.CycleEndAt))
}

func trafficAlertStep(used, limit int64, startThreshold float64) (step int, reached bool) {
	if used <= 0 || limit <= 0 || startThreshold <= 0 {
		return 0, false
	}
	pct := float64(used) / float64(limit) * 100.0
	if pct < startThreshold {
		return 0, false
	}
	baseStep := min(int(math.Ceil(startThreshold/5.0)*5.0), 100)
	return max(int(math.Floor(pct/5.0)*5.0), baseStep), true
}

func trafficCycleKey(traffic trafficledger.DisplayTraffic) string {
	if traffic.Mode == trafficledger.ModeAgent {
		return "agent"
	}
	if traffic.CycleStartAt != nil {
		return strconv.FormatInt(traffic.CycleStartAt.UTC().Unix(), 10)
	}
	return "current"
}

func trafficAlertCacheKey(uuid, cycleKey string) string {
	return "traffic:" + uuid + ":" + cycleKey
}

// SyncTrafficAlertStep marks a specific cycle threshold as already notified.
func SyncTrafficAlertStep(uuid, cycleKey string, step int, expiration ...time.Duration) {
	if uuid == "" || cycleKey == "" {
		return
	}
	ttl := ttlcache.DefaultExpiration
	if len(expiration) > 0 {
		ttl = expiration[0]
	}
	trafficAlertMu.Lock()
	defer trafficAlertMu.Unlock()
	setTrafficAlertLocked(uuid, cycleKey, step, ttl)
}

func trafficAlertTTL(mode string, cycleEnd *time.Time) time.Duration {
	if mode == trafficledger.ModeAgent {
		return ttlcache.DefaultExpiration
	}
	if cycleEnd == nil {
		return ttlcache.NoExpiration
	}
	ttl := time.Until(cycleEnd.UTC()) + time.Minute
	if ttl <= 0 {
		return time.Minute
	}
	return ttl
}

// ResetTrafficAlertState clears all cached threshold steps for one client.
func ResetTrafficAlertState(uuid string) {
	trafficAlertMu.Lock()
	defer trafficAlertMu.Unlock()
	prefix := "traffic:" + uuid + ":"
	trafficCache.DeleteFunc(func(key string) bool {
		return strings.HasPrefix(key, prefix)
	})
	if err := saveTrafficAlert(dbcore.GetDBInstanceIfInitialized(), uuid, "", 0, 0); err != nil {
		logger.Errorf("notifier", "clear traffic alert for %s: %v", uuid, err)
	}
}

func computeUsedByType(t string, up, down int64) int64 {
	switch t {
	case "up":
		return up
	case "down":
		return down
	case "sum":
		return up + down
	case "min":
		return min(up, down)
	default: // "max"
		return max(up, down)
	}
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
