package jsonrpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/database/tasks"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/lifecycle"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

// admin.misc.go
// 杂项 admin RPC2 方法：会话管理、设置、客户端排序。

func parseUintKey(s string) (uint, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	return uint(v), err
}

func init() {
	RegisterWithGroupAndMeta("getSessions", rpc.RoleAdmin, adminGetSessions, &rpc.MethodMeta{
		Name:    "admin:getSessions",
		Summary: "List all login sessions",
		Returns: "{ current: string, data: Session[] }",
	})
	RegisterWithGroupAndMeta("deleteSession", rpc.RoleAdmin, adminDeleteSession, &rpc.MethodMeta{
		Name:    "admin:deleteSession",
		Summary: "Delete a session by public session ID",
		Params: []rpc.ParamMeta{
			{Name: "session", Type: "string", Required: true, Description: "Opaque session identifier returned by admin:getSessions"},
		},
		Returns: "null",
	})
	RegisterWithGroupAndMeta("deleteAllSessions", rpc.RoleAdmin, adminDeleteAllSessions, &rpc.MethodMeta{
		Name:    "admin:deleteAllSessions",
		Summary: "Delete all sessions",
		Returns: "null",
	})
	RegisterWithGroupAndMeta("getSettings", rpc.RoleAdmin, adminGetSettings, &rpc.MethodMeta{
		Name:    "admin:getSettings",
		Summary: "Get all settings",
		Returns: "object",
	})
	RegisterWithGroupAndMeta("getLastRunVersion", rpc.RoleAdmin, adminGetLastRunVersion, &rpc.MethodMeta{
		Name:    "admin:getLastRunVersion",
		Summary: "Get the version recorded before this startup",
		Returns: "{ last_run_version: string | null }",
	})
	RegisterWithGroupAndMeta("editSettings", rpc.RoleAdmin, adminEditSettings, &rpc.MethodMeta{
		Name:             "admin:editSettings",
		Summary:          "Update settings (partial)",
		Description:      "Pass setting key/value pairs directly in the parameter object.",
		AdditionalParams: true,
		Returns:          "null | { restart_required: true, guide_path: string }",
	})
	RegisterWithGroupAndMeta("clearAllRecords", rpc.RoleAdmin, adminClearAllRecords, &rpc.MethodMeta{
		Name:    "admin:clearAllRecords",
		Summary: "Delete all load and ping records",
		Returns: "null",
	})
	RegisterWithGroupAndMeta("orderClients", rpc.RoleAdmin, adminOrderClients, &rpc.MethodMeta{
		Name:             "admin:orderClients",
		Summary:          "Reorder clients (map of uuid->weight)",
		Description:      "Pass either { \"<uuid>\": <weight> } directly or { \"order\": { \"<uuid>\": <weight> } }.",
		AdditionalParams: true,
		Params: []rpc.ParamMeta{
			{Name: "order", Type: "object", Description: "Optional wrapper map of client UUID -> integer weight"},
		},
		Returns: "null",
	})
}

func adminGetSessions(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	ss, err := accounts.GetAllSessionInfos()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve sessions: "+err.Error(), nil)
	}
	current := ""
	if meta := rpc.MetaFromContext(ctx); meta != nil && meta.SessionToken != "" {
		current = accounts.SessionPublicID(meta.SessionToken)
	}
	return map[string]any{"current": current, "data": ss}, nil
}

func adminDeleteSession(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Session string `json:"session"`
		ID      string `json:"id"`
	}
	req.BindParams(&params)
	identifier := strings.TrimSpace(params.Session)
	if identifier == "" {
		identifier = strings.TrimSpace(params.ID)
	}
	if identifier == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "session is required", nil)
	}
	existing, found, err := accounts.DeleteSessionByIdentifier(identifier)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to delete session: "+err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	displayID := identifier
	if found && existing != nil {
		displayID = accounts.SessionPublicIDFromHash(existing.Session)
	} else {
		displayID = auditlog.MaskToken(identifier)
	}
	parts := []string{"Delete session: session=" + displayID}
	if found && existing != nil {
		if userLabel := auditlog.FormatUserUUID(existing.UUID); userLabel != "" {
			parts = append(parts, "user="+userLabel)
		}
		if existing.LoginMethod != "" {
			parts = append(parts, "method="+existing.LoginMethod)
		}
		if existing.Ip != "" {
			parts = append(parts, "session_ip="+existing.Ip)
		}
		if existing.UserAgent != "" {
			parts = append(parts, "ua="+auditlog.Truncate(existing.UserAgent, 120))
		}
	}
	auditlog.Log(ip, actor, strings.Join(parts, ", "), "info")
	return nil, nil
}

func adminDeleteAllSessions(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var count int64
	_ = dbcore.GetDBInstance().Model(&models.Session{}).Count(&count).Error
	if err := accounts.DeleteAllSessions(); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to delete all sessions: "+err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, fmt.Sprintf("Delete all sessions: count=%d", count), "warn")
	return nil, nil
}

func adminGetSettings(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	cst, err := config.GetAll()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get settings: "+err.Error(), nil)
	}
	return cst, nil
}

func adminGetLastRunVersion(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	return map[string]any{"last_run_version": dbcore.LastRunVersion()}, nil
}

// metricStoreConfigKeys 是与 metrics 独立数据库及 rollup 策略相关、需要
// 触发连接测试 + 热重载的配置键。
//
// 注意：metric_store_enabled 已废弃（metric store 始终启用），不再纳入此集合。
var metricStoreConfigKeys = map[string]struct{}{
	metricstore.MetricDBDriverKey:                         {},
	metricstore.MetricDBDSNKey:                            {},
	metricstore.MetricTablePrefixKey:                      {},
	metricstore.MetricMaxOpenConnsKey:                     {},
	metricstore.MetricMaxIdleConnsKey:                     {},
	metricstore.MetricRollupMinuteRetentionMinutesKey:     {},
	metricstore.MetricRollupFiveMinuteRetentionMinutesKey: {},
	metricstore.MetricRollupHourRetentionHoursKey:         {},
}

// metricKeysTouched 判断本次设置变更是否涉及 metrics 数据库相关键。
func metricKeysTouched(cfg map[string]interface{}) bool {
	for key := range cfg {
		if _, ok := metricStoreConfigKeys[key]; ok {
			return true
		}
	}
	return false
}

func adminEditSettings(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	cfg := make(map[string]interface{})
	if err := req.BindParams(&cfg); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid or missing request body: "+err.Error(), nil)
	}
	removeRetiredLowResourceMode(cfg)
	if timezone, exists := cfg[config.TrafficDefaultTimezoneKey]; exists {
		value, ok := timezone.(string)
		if !ok {
			return nil, rpc.MakeError(rpc.InvalidParams, "traffic_default_timezone must be a string", nil)
		}
		value = strings.TrimSpace(value)
		if value != "" {
			if _, err := time.LoadLocation(value); err != nil {
				return nil, rpc.MakeError(rpc.InvalidParams, "traffic_default_timezone must be a valid IANA timezone", nil)
			}
		}
		cfg[config.TrafficDefaultTimezoneKey] = value
	}
	if err := validateMetricRollupSettingChanges(cfg); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}

	// 若本次修改涉及 metrics 数据库配置，则在落库前先用「当前配置 + 本次改动」
	// 合并出的目标配置做一次连接测试。metric store 始终启用，只要触及 metrics
	// 相关键就做连接测试，避免把明显无效的连接串保存给用户。
	touchedMetric := metricKeysTouched(cfg)
	if touchedMetric {
		// 数据库类型不再由前端显式选择，而是根据 DSN 自动推断后写回配置，
		// 使后续连接测试、热重载和初始化都使用一致的 driver。
		if v, ok := cfg[metricstore.MetricDBDSNKey]; ok {
			if dsn, ok := v.(string); ok {
				dsn = strings.TrimSpace(dsn)
				cfg[metricstore.MetricDBDSNKey] = dsn
				if driver, inferred := metricstore.InferDriverFromDSN(dsn); inferred {
					cfg[metricstore.MetricDBDriverKey] = string(driver)
				}
			}
		}

		merged, err := mergedMetricConfig(cfg)
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to resolve metric store config: "+err.Error(), nil)
		}
		testCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := metricstore.TestConnection(testCtx, merged); err != nil {
			cancel()
			return nil, rpc.MakeError(rpc.InvalidParams,
				"Metrics database connection test failed: "+err.Error(), nil)
		}
		cancel()
	}

	beforeCfg, _ := config.GetAll()
	if err := config.SetMany(cfg); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to update settings: "+err.Error(), nil)
	}

	// 配置已落库，热重载 metric store（无需重启）。旧结构必须在下一次
	// 启动前进入受限迁移页，不能在普通 HTTP 服务仍运行时切换路由。
	if touchedMetric {
		reloadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := metricstore.Reload(reloadCtx); err != nil {
			cancel()
			if errors.Is(err, metricstore.ErrStructureUpgradeRequired) {
				auditSettingsUpdate(ctx, beforeCfg, cfg)
				lifecycle.RequestRestart(lifecycle.RestartForMetricStoreStructureUpgrade)
				return map[string]any{
					"restart_required": true,
					"guide_path":       "/admin/database-migration",
				}, nil
			}
			return nil, rpc.MakeError(rpc.InternalError,
				"Settings saved but metrics database hot reload failed: "+err.Error(), nil)
		}
		cancel()
	}

	auditSettingsUpdate(ctx, beforeCfg, cfg)
	return nil, nil
}

func auditSettingsUpdate(ctx context.Context, beforeCfg, cfg map[string]interface{}) {
	changedKeys, diffLines := auditlog.FormatDiff(beforeCfg, cfg)
	var message string
	if len(changedKeys) > 0 {
		summary := "Update settings: " + strings.Join(changedKeys, ", ")
		message = auditlog.JoinLines(summary, diffLines...)
	} else {
		keys := make([]string, 0, len(cfg))
		for k := range cfg {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			message = "Update settings (no effective changes): " + strings.Join(keys, ", ")
		} else {
			message = "Update settings (empty)"
		}
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, message, "info")
}

// removeRetiredLowResourceMode keeps older admin clients from recreating its
// config row after the startup migration removes it.
func removeRetiredLowResourceMode(cfg map[string]interface{}) {
	delete(cfg, "low_resource_mode")
}

// mergedMetricConfig 读取当前持久化的 metric store 配置，并把本次请求中涉及的
// metrics 相关键覆盖上去，得到「即将生效」的目标配置，用于落库前的连接测试。
func mergedMetricConfig(cfg map[string]interface{}) (*metricstore.MetricStoreConfig, error) {
	merged, err := config.GetManyAs[metricstore.MetricStoreConfig]()
	if err != nil {
		return nil, err
	}

	if v, ok := cfg[metricstore.MetricDBDriverKey]; ok {
		if s, ok := v.(string); ok {
			merged.Driver = s
		}
	}

	if v, ok := cfg[metricstore.MetricDBDSNKey]; ok {
		if s, ok := v.(string); ok {
			merged.DSN = s
		}
	}
	if v, ok := cfg[metricstore.MetricTablePrefixKey]; ok {
		if s, ok := v.(string); ok {
			merged.TablePrefix = s
		}
	}
	if v, ok := cfg[metricstore.MetricMaxOpenConnsKey]; ok {
		merged.MaxOpenConns = toInt(v, merged.MaxOpenConns)
	}
	if v, ok := cfg[metricstore.MetricMaxIdleConnsKey]; ok {
		merged.MaxIdleConns = toInt(v, merged.MaxIdleConns)
	}
	if v, ok := cfg[metricstore.MetricRollupMinuteRetentionMinutesKey]; ok {
		merged.RollupMinuteRetentionMinutes = toInt(v, merged.RollupMinuteRetentionMinutes)
	}
	if v, ok := cfg[metricstore.MetricRollupFiveMinuteRetentionMinutesKey]; ok {
		merged.RollupFiveMinuteRetentionMinutes = toInt(v, merged.RollupFiveMinuteRetentionMinutes)
	}
	if v, ok := cfg[metricstore.MetricRollupHourRetentionHoursKey]; ok {
		merged.RollupHourRetentionHours = toInt(v, merged.RollupHourRetentionHours)
	}

	return merged, nil
}

func validateMetricRollupSettingChanges(cfg map[string]interface{}) error {
	keys := []string{
		metricstore.MetricRollupMinuteRetentionMinutesKey,
		metricstore.MetricRollupFiveMinuteRetentionMinutesKey,
		metricstore.MetricRollupHourRetentionHoursKey,
	}
	for _, key := range keys {
		value, ok := cfg[key]
		if !ok {
			continue
		}
		n, err := metricRollupSettingInt(value)
		if err != nil || n <= 0 {
			return fmt.Errorf("%s must be a positive integer", key)
		}
	}
	return nil
}

func metricRollupSettingInt(value any) (int, error) {
	maxInt := float64(^uint(0) >> 1)
	switch value := value.(type) {
	case int:
		return value, nil
	case int8:
		return int(value), nil
	case int16:
		return int(value), nil
	case int32:
		return int(value), nil
	case int64:
		if float64(value) > maxInt || float64(value) < -maxInt-1 {
			return 0, fmt.Errorf("integer overflow")
		}
		return int(value), nil
	case uint:
		if float64(value) > maxInt {
			return 0, fmt.Errorf("integer overflow")
		}
		return int(value), nil
	case uint8:
		return int(value), nil
	case uint16:
		return int(value), nil
	case uint32:
		if float64(value) > maxInt {
			return 0, fmt.Errorf("integer overflow")
		}
		return int(value), nil
	case uint64:
		if float64(value) > maxInt {
			return 0, fmt.Errorf("integer overflow")
		}
		return int(value), nil
	case float32:
		return metricRollupSettingInt(float64(value))
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value > maxInt || value < -maxInt-1 {
			return 0, fmt.Errorf("not an integer")
		}
		return int(value), nil
	case string:
		return strconv.Atoi(strings.TrimSpace(value))
	default:
		return 0, fmt.Errorf("unsupported numeric type")
	}
}

// toInt 将 JSON 解码得到的任意值（通常是 float64 或 string）转换为 int，失败时返回 fallback。
func toInt(v any, fallback int) int {

	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	case int64:
		return int(val)
	case string:
		if n, err := strconv.Atoi(val); err == nil {
			return n
		}
	}
	return fallback
}

func adminClearAllRecords(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	metricstore.DeleteAllRecords(ctx)
	tasks.DeleteAllPingRecords()
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, "Clear all load and ping records (all clients)", "warn")
	return nil, nil
}

func adminOrderClients(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var order map[string]int
	if err := req.BindParams(&order); err != nil {
		var wrapped struct {
			Order map[string]int `json:"order"`
		}
		if err2 := req.BindParams(&wrapped); err2 != nil || wrapped.Order == nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Invalid or missing request body: "+err.Error(), nil)
		}
		order = wrapped.Order
	}
	db := dbcore.GetDBInstance()
	for uuid, weight := range order {
		if err := db.Model(&models.Client{}).Where("uuid = ?", uuid).Update("weight", weight).Error; err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to update client weight: "+err.Error(), nil)
		}
	}
	type orderItem struct {
		uuid   string
		weight int
	}
	items := make([]orderItem, 0, len(order))
	for uuid, weight := range order {
		if strings.TrimSpace(uuid) == "" {
			continue
		}
		items = append(items, orderItem{uuid: strings.TrimSpace(uuid), weight: weight})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].weight != items[j].weight {
			return items[i].weight < items[j].weight
		}
		return items[i].uuid < items[j].uuid
	})
	uuids := make([]string, len(items))
	for i, item := range items {
		uuids[i] = item.uuid
	}
	labels := auditlog.FormatClientUUIDs(uuids)
	entries := make([]string, 0, len(items))
	for i, item := range items {
		label := item.uuid
		if i < len(labels) && labels[i] != "" {
			label = labels[i]
		}
		entries = append(entries, fmt.Sprintf("%s=%d", label, item.weight))
	}
	actor, ip := auditActor(ctx)
	summary := fmt.Sprintf("Order clients: updated %d client(s)", len(items))
	auditlog.Log(ip, actor, auditlog.JoinLines(summary, strings.Join(entries, ", ")), "info")
	return nil, nil
}
