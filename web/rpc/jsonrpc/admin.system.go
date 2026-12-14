package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/database/tasks"

	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/pkg/rpc"
	v2 "github.com/komari-monitor/komari/protocol/v2"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/utils/geoip"
	"github.com/komari-monitor/komari/utils/messageSender"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
	"gorm.io/gorm"
)

// admin.system.go
// 系统/运维类 RPC2 方法（admin 命名空间）：日志、远程执行、测试。

func init() {
	RegisterWithGroupAndMeta("getLogs", rpc.RoleAdmin, adminGetLogs, &rpc.MethodMeta{
		Name:    "admin:getLogs",
		Summary: "Get audit logs (paged, optionally filtered by message type)",
		Params: []rpc.ParamMeta{
			{Name: "limit", Type: "string", Description: "Page size (default 100)"},
			{Name: "page", Type: "string", Description: "One-based page number (default 1)"},
			{Name: "msg_type", Type: "string", Description: "Optional exact message type filter"},
			{Name: "q", Type: "string", Description: "Optional message, IP, or UUID search"},
		},
		Returns: "{ logs: Log[], total: number }",
	})
	RegisterWithGroupAndMeta("exec", rpc.RoleAdmin, adminExec, &rpc.MethodMeta{
		Name:        "admin:exec",
		Summary:     "Execute a command on clients (Linux sh / Windows PowerShell)",
		Description: "Executes a command on one or more clients. Pass wait_seconds > 0 for synchronous execution that returns results immediately when finished (falling back to running task_id on timeout).",
		Params: []rpc.ParamMeta{
			{Name: "command", Type: "string", Required: true, Description: "Shell (Linux/macOS) or PowerShell (Windows) command to execute"},
			{Name: "clients", Type: "string[]", Required: true, Description: "Target client UUIDs"},
			{Name: "wait_seconds", Type: "number", Required: false, Description: "Optional synchronous wait timeout in seconds (0 = async task_id only, max 300)"},
			{Name: "max_output_bytes", Type: "number", Required: false, Description: "Optional output truncation limit per client when wait_seconds > 0"},
		},
		Returns: "{ task_id, clients, queued_clients, offline_clients?, completed?, timed_out?, results? }",
	})

	regMeta("testSendMessage", adminTestSendMessage, rpc.MethodMeta{
		Summary: "Send a test notification",
		Returns: "null",
	})
	regMeta("testGeoip", adminTestGeoip, rpc.MethodMeta{
		Summary: "Test GeoIP lookup",
		Params: []rpc.ParamMeta{
			{Name: "ip", Type: "string", Description: "IPv4 or IPv6 address (defaults to caller remote IP)"},
		},
		Returns: "GeoIP record",
	})
	// 远程命令执行属敏感操作：除 admin 角色外，还需通过敏感操作二次验证。
	rpc.MarkSensitive("admin:exec")
}

func adminGetLogs(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Limit   string `json:"limit"`
		Page    string `json:"page"`
		MsgType string `json:"msg_type"`
		Query   string `json:"q"`
	}
	req.BindParams(&params)
	if params.Limit == "" {
		params.Limit = "100"
	}
	if params.Page == "" {
		params.Page = "1"
	}
	limitInt, err := strconv.Atoi(params.Limit)
	if err != nil || limitInt <= 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid limit: "+params.Limit, nil)
	}
	pageInt, err := strconv.Atoi(params.Page)
	if err != nil || pageInt <= 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid page: "+params.Page, nil)
	}
	db := dbcore.GetDBInstance()
	logs, total, err := queryAdminLogs(db, limitInt, pageInt, params.MsgType, params.Query)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve logs: "+err.Error(), nil)
	}
	return map[string]any{"logs": logs, "total": total}, nil
}

func queryAdminLogs(db *gorm.DB, limit, page int, msgType, search string) ([]models.Log, int64, error) {
	var logs []models.Log
	var total int64
	offset := (page - 1) * limit
	countQuery := filterAdminLogs(db.Model(&models.Log{}), msgType, search)
	logsQuery := filterAdminLogs(db.Model(&models.Log{}), msgType, search)
	if err := countQuery.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := logsQuery.Order("time desc").Limit(limit).Offset(offset).Find(&logs).Error; err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

func filterAdminLogs(query *gorm.DB, msgType, search string) *gorm.DB {
	query = filterAdminLogsByMessageType(query, msgType)
	return filterAdminLogsBySearch(query, search)
}

func filterAdminLogsByMessageType(query *gorm.DB, msgType string) *gorm.DB {
	if msgType = strings.TrimSpace(msgType); msgType != "" {
		return query.Where("msg_type = ?", msgType)
	}
	return query
}

func filterAdminLogsBySearch(query *gorm.DB, search string) *gorm.DB {
	if search = strings.TrimSpace(search); search != "" {
		pattern := "%" + search + "%"
		return query.Where(
			"message LIKE ? OR ip LIKE ? OR uuid LIKE ?",
			pattern,
			pattern,
			pattern,
		)
	}
	return query
}

func adminExec(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Command        string   `json:"command"`
		Clients        []string `json:"clients"`
		WaitSeconds    float64  `json:"wait_seconds"`
		MaxOutputBytes int      `json:"max_output_bytes"`
	}

	req.BindParams(&params)
	if strings.TrimSpace(params.Command) == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Command cannot be empty", nil)
	}
	if len(params.Clients) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "clients is required", nil)
	}
	const maxExecWaitSeconds = 300.0
	if params.WaitSeconds < 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "wait_seconds must be non-negative", nil)
	}
	if params.WaitSeconds > maxExecWaitSeconds {
		params.WaitSeconds = maxExecWaitSeconds
	}
	if params.MaxOutputBytes < 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "max_output_bytes must be non-negative", nil)
	}

	var onlineClients, queuedClients, offlineClients []string
	for _, uuid := range params.Clients {
		if client := agent_runtime.GetConnectedClients()[uuid]; client != nil {
			onlineClients = append(onlineClients, uuid)
		} else if agent_runtime.IsAgentOnline(uuid) {
			queuedClients = append(queuedClients, uuid)
		} else {
			offlineClients = append(offlineClients, uuid)
		}
	}
	if len(onlineClients) == 0 && len(queuedClients) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "No clients connected", nil)
	}
	taskId := utils.GenerateRandomString(16)
	taskClients := append(append([]string{}, onlineClients...), queuedClients...)
	taskClients = append(taskClients, offlineClients...)
	if err := tasks.CreateTask(taskId, taskClients, params.Command); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to create task: "+err.Error(), nil)
	}

	var (
		waitCh     <-chan struct{}
		waitCancel func()
	)
	if params.WaitSeconds > 0 {
		waitCh, waitCancel = tasks.RegisterTaskWaiter(taskId)
		defer waitCancel()
	}

	for _, uuid := range onlineClients {
		payload, _ := json.Marshal(v2.Request{JSONRPC: v2.Version, Method: v2.MethodAgentExec, Params: v2.ExecParams{TaskID: taskId, Command: params.Command}})
		client := agent_runtime.GetConnectedClients()[uuid]
		if client == nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Client connection is null: "+uuid, nil)
		}
		if err := client.WriteMessage(websocket.TextMessage, payload); err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Client connection is broke: "+uuid, nil)
		}
	}
	for _, uuid := range queuedClients {
		agent_runtime.DispatchV2Event(uuid, v2.MethodAgentExec, v2.ExecParams{TaskID: taskId, Command: params.Command})
	}
	actor, ip := auditActor(ctx)
	dispatched := append(append([]string{}, onlineClients...), queuedClients...)
	dispatchedFormatted := auditlog.FormatClientUUIDs(dispatched)
	offlineFormatted := auditlog.FormatClientUUIDs(offlineClients)
	execSummary := fmt.Sprintf(
		"Remote exec: task_id=%s, targets=%d (online=%d, queued=%d, offline=%d)",
		taskId, len(taskClients), len(onlineClients), len(queuedClients), len(offlineClients),
	)
	execDetails := make([]string, 0, 3)
	if clientsLine := auditlog.JoinLabels(dispatchedFormatted); clientsLine != "" {
		execDetails = append(execDetails, "Clients: "+clientsLine)
	}
	if offlineLine := auditlog.JoinLabels(offlineFormatted); offlineLine != "" {
		execDetails = append(execDetails, "Offline: "+offlineLine)
	}
	execDetails = append(execDetails, "Command: "+auditlog.Truncate(strings.TrimSpace(params.Command), 2000))
	auditlog.Log(ip, actor, auditlog.JoinLines(execSummary, execDetails...), "warn")
	if len(offlineClients) > 0 {
		for _, uuid := range offlineClients {
			tasks.SaveTaskResult(taskId, uuid, "Client offline!", -1, time.Now().UTC())
		}
	}
	if params.WaitSeconds > 0 {
		waitDur := time.Duration(params.WaitSeconds * float64(time.Second))
		results, completed, err := tasks.WaitForTask(ctx, taskId, taskClients, waitCh, waitDur)
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed while waiting for task results: "+err.Error(), nil)
		}
		if params.MaxOutputBytes > 0 {
			for i := range results {
				results[i].Result = truncateOutputBytes(results[i].Result, params.MaxOutputBytes)
			}
		}
		return map[string]any{
			"task_id":         taskId,
			"clients":         onlineClients,
			"queued_clients":  queuedClients,
			"offline_clients": offlineClients,
			"completed":       completed,
			"timed_out":       !completed,
			"results":         projectTaskResults(results),
		}, nil
	}
	return map[string]any{
		"task_id":        taskId,
		"clients":        onlineClients,
		"queued_clients": queuedClients,
	}, nil
}

func truncateOutputBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return fmt.Sprintf("%s\n... (truncated, total %d bytes)", s[:cut], len(s))
}

func adminTestSendMessage(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	actor, ip := auditActor(ctx)
	if err := messageSender.SendNotificationWithActor(ip, actor, models.EventMessage{
		Event:   "Test",
		Time:    time.Now().UTC(),
		Message: "This is a test message from Komari.",
	}); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to send message: "+err.Error(), nil)
	}
	return nil, nil
}

func adminTestGeoip(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		IP string `json:"ip"`
	}
	req.BindParams(&params)
	ip := params.IP
	if ip == "" {
		if meta := rpc.MetaFromContext(ctx); meta != nil {
			ip = meta.RemoteIP
		}
	}
	cfg, err := config.GetAs[bool](config.GeoIpEnabledKey, false)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get configuration: "+err.Error(), nil)
	}
	if !cfg {
		return nil, rpc.MakeError(rpc.InvalidParams, "GeoIP is not enabled in the configuration.", nil)
	}
	record, err := geoip.GetGeoInfo(net.ParseIP(ip))
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to get GeoIP record: "+err.Error(), nil)
	}
	return record, nil
}
