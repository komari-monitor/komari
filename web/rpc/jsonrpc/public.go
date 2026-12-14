package jsonrpc

import (
	"context"
	"strconv"
	"time"

	"github.com/komari-monitor/komari/database"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/database/tasks"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/utils"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
)

// public.go
// 公开（guest 可访问）的只读 RPC2 方法。命名空间 public:* 对 guest 开放。
// 这些方法保持与原 REST 接口完全一致的响应形状。

func init() {
	rpc.Allow("public:*", rpc.RoleGuest)
	regPublicMeta("getMe", publicGetMe, rpc.MethodMeta{
		Summary: "Get current user info (guest-aware)",
	})
	regPublicMeta("getNodesInformation", publicGetNodesInformation, rpc.MethodMeta{
		Summary: "List visible nodes (basic info)",
		Returns: "Client[]",
	})
	regPublicMeta("getPublicSettings", publicGetPublicSettings, rpc.MethodMeta{
		Summary: "Get public site settings",
	})
	regPublicMeta("getVersion", publicGetVersion, rpc.MethodMeta{
		Summary: "Get server version",
	})
	regPublicMeta("getClientRecentRecords", publicGetClientRecentRecords, rpc.MethodMeta{
		Summary: "Get a client's recent records",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
		},
	})
	regPublicMeta("getRecordsByUUID", publicGetRecordsByUUID, rpc.MethodMeta{
		Summary: "Get load records for a client",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Required: true, Description: "Client UUID"},
			{Name: "load_type", Type: "string", Description: "cpu|gpu|ram|swap|load|temp|disk|network|process|connections|all"},
			{Name: "hours", Type: "string", Description: "Lookback hours (default '4')"},
		},
	})
	regPublicMeta("getPingRecords", publicGetPingRecords, rpc.MethodMeta{
		Summary: "Get ping records",
		Params: []rpc.ParamMeta{
			{Name: "uuid", Type: "string", Description: "Client UUID (required unless task_id set)"},
			{Name: "task_id", Type: "string", Description: "Ping task ID"},
			{Name: "hours", Type: "string", Description: "Lookback hours"},
			{Name: "max_count", Type: "integer", Description: "Maximum points"},
		},
	})
	regPublicMeta("getPublicPingTasks", publicGetPublicPingTasks, rpc.MethodMeta{
		Summary: "List public ping tasks",
	})
}

func regPublic(name string, h rpc.Handler, summary string) {
	RegisterWithGroupAndMeta(name, "public", h, &rpc.MethodMeta{Name: "public:" + name, Summary: summary})
}

func regPublicMeta(name string, h rpc.Handler, meta rpc.MethodMeta) {
	meta.Name = "public:" + name
	RegisterWithGroupAndMeta(name, "public", h, &meta)
}

// isLoginFromCtx 依据 meta 判断是否为已登录管理员。
func isLoginFromCtx(ctx context.Context) bool {
	if meta := rpc.MetaFromContext(ctx); meta != nil {
		return meta.Principal != nil && meta.Principal.HasRole(rpc.RoleAdmin)
	}
	return false
}

func publicGetNodesInformation(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	clientList, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve client information: "+err.Error(), nil)
	}
	isLogin := isLoginFromCtx(ctx)
	j := 0
	for i := 0; i < len(clientList); i++ {
		if clientList[i].Hidden && !isLogin {
			continue
		}
		clientList[i].IPv4 = ""
		clientList[i].IPv6 = ""
		clientList[i].Remark = ""
		clientList[i].Version = ""
		clientList[i].Token = ""
		clientList[j] = clientList[i]
		j++
	}
	clientList = clientList[:j]
	return clientList, nil
}

func publicGetPublicSettings(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	p, e := database.GetPublicInfo()
	if e != nil {
		return nil, rpc.MakeError(rpc.InternalError, e.Error(), nil)
	}
	// 临时访问许可由 transport 层在 meta 标注；此处沿用原逻辑判断 temp_key。
	if meta := rpc.MetaFromContext(ctx); meta != nil && meta.TempShareValid {
		p["private_site"] = false
	}
	return p, nil
}

func publicGetVersion(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	return map[string]any{
		"version": utils.CurrentVersion,
		"hash":    utils.VersionHash,
	}, nil
}

// publicGetMe 返回当前用户信息；未登录时返回 Guest 占位，保持原 /api/me 的扁平形状。
func publicGetMe(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	guest := map[string]any{"username": "Guest", "logged_in": false}
	meta := rpc.MetaFromContext(ctx)
	if meta == nil || meta.User == nil {
		return guest, nil
	}
	u := meta.User
	resp := map[string]any{
		"username":       u.Username,
		"logged_in":      true,
		"uuid":           u.UUID,
		"sso_type":       u.SSOType,
		"sso_id":         u.SSOID,
		"2fa_enabled":    u.TwoFactor != "",
		"2fa_enabled_at": u.TwoFactorEnabledAt,
	}
	if u.TwoFactor != "" && meta.SessionToken != "" {
		if exp, ok := accounts.GetStepUpExpiry(meta.SessionToken, u.UUID, meta.RemoteIP); ok {
			resp["step_up_expires_at"] = exp
		}
	}
	return resp, nil
}

func publicGetClientRecentRecords(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	req.BindParams(&params)
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
	}
	if !isLoginFromCtx(ctx) && isHiddenClient(params.UUID) {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil) // 防止未登录获取隐藏客户端
	}
	return agent_runtime.GetRecentReports(params.UUID), nil
}

// isHiddenClient 查询指定 uuid 是否为隐藏节点。
func isHiddenClient(uuid string) bool {
	var hiddenClients []models.Client
	db := dbcore.GetDBInstance()
	_ = db.Select("uuid").Where("hidden = ?", true).Find(&hiddenClients).Error
	for _, cli := range hiddenClients {
		if cli.UUID == uuid {
			return true
		}
	}
	return false
}

func publicGetRecordsByUUID(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID     string `json:"uuid"`
		LoadType string `json:"load_type"`
		Hours    string `json:"hours"`
	}
	req.BindParams(&params)
	isLogin := isLoginFromCtx(ctx)
	if !isLogin && params.UUID != "" && isHiddenClient(params.UUID) {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
	}
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
	}
	hours := params.Hours
	if hours == "" {
		hours = "4"
	}
	hoursInt, err := strconv.Atoi(hours)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid hours parameter", nil)
	}
	validLoadTypes := map[string]bool{
		"cpu": true, "ram": true, "swap": true,
		"load": true, "temp": true, "disk": true, "network": true,
		"process": true, "connections": true, "all": true, "": true,
	}
	if !validLoadTypes[params.LoadType] {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid load_type parameter", nil)
	}
	now := time.Now().UTC()
	clientRecords, err := metricstore.QueryRecords(ctx, params.UUID, now.Add(-time.Duration(hoursInt)*time.Hour), now, metricstore.RecordQueryOptions{
		MetricNames: metricstore.LoadTypeMetricNames(params.LoadType),
	})
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch records: "+err.Error(), nil)
	}
	response := map[string]any{
		"records": clientRecords,
		"count":   len(clientRecords),
	}
	if params.LoadType != "" && params.LoadType != "all" {
		filtered := filterPublicRecordsByLoadType(clientRecords, params.LoadType)
		response = map[string]any{
			"records":   filtered,
			"count":     len(filtered),
			"load_type": params.LoadType,
		}
	}
	if params.LoadType == "" || params.LoadType == "all" || params.LoadType == "gpu" {
		gpuRecords, err := metricstore.GetGPURecordsByClientAndTime(ctx, params.UUID, now.Add(-time.Duration(hoursInt)*time.Hour), now)
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch GPU records: "+err.Error(), nil)
		}
		if len(gpuRecords) > 0 {
			gpuDevices := make(map[string]any)
			for _, record := range gpuRecords {
				deviceKey := strconv.Itoa(record.DeviceIndex)
				if gpuDevices[deviceKey] == nil {
					gpuDevices[deviceKey] = map[string]any{
						"device_index": record.DeviceIndex,
						"device_name":  record.DeviceName,
						"records":      []models.GPURecord{},
					}
				}
				device := gpuDevices[deviceKey].(map[string]any)
				recs := device["records"].([]models.GPURecord)
				device["records"] = append(recs, record)
				gpuDevices[deviceKey] = device
			}
			response["gpu_devices"] = gpuDevices
			response["has_gpu_data"] = true
		} else {
			response["has_gpu_data"] = false
		}
	}
	return response, nil
}

func publicGetPublicPingTasks(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	pingTasks, err := tasks.GetAllPingTasks()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	type publicPingTask struct {
		Id        uint     `json:"id"`
		Weight    int      `json:"weight"`
		Name      string   `json:"name"`
		Clients   []string `json:"clients"`
		DefaultOn bool     `json:"default_on"`
		Type      string   `json:"type"`
		Interval  int      `json:"interval"`
	}
	out := make([]publicPingTask, len(pingTasks))
	for i, task := range pingTasks {
		out[i] = publicPingTask{
			Id:        task.Id,
			Weight:    task.Weight,
			Name:      task.Name,
			Clients:   task.Clients,
			DefaultOn: task.DefaultOn,
			Type:      task.Type,
			Interval:  task.Interval,
		}
	}
	return out, nil
}

// filterPublicRecordsByLoadType 复刻原 public 接口的字段投影逻辑。
func filterPublicRecordsByLoadType(recs []models.Record, loadType string) []map[string]any {
	out := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		record := map[string]any{"client": r.Client, "time": r.Time}
		p := metricstore.ProjectLoad(r, loadType)
		switch loadType {
		case "cpu":
			record["cpu"] = *p.Cpu
		case "gpu":
			record["gpu"] = *p.Gpu
		case "ram":
			record["ram"] = *p.Ram
			record["ram_total"] = *p.RamTotal
			if *p.RamTotal > 0 {
				record["ram_percent"] = float32(*p.Ram) / float32(*p.RamTotal) * 100
			}
		case "swap":
			record["swap"] = *p.Swap
			record["swap_total"] = *p.SwapTotal
			if *p.SwapTotal > 0 {
				record["swap_percent"] = float32(*p.Swap) / float32(*p.SwapTotal) * 100
			}
		case "load":
			record["load"] = *p.Load
		case "temp":
			record["temp"] = *p.Temp
		case "disk":
			record["disk"] = *p.Disk
			record["disk_total"] = *p.DiskTotal
			if *p.DiskTotal > 0 {
				record["disk_percent"] = float32(*p.Disk) / float32(*p.DiskTotal) * 100
			}
		case "network":
			record["net_in"] = *p.NetIn
			record["net_out"] = *p.NetOut
			record["net_total_up"] = *p.NetTotalUp
			record["net_total_down"] = *p.NetTotalDown
		case "process":
			record["process"] = *p.Process
		case "connections":
			record["connections"] = *p.Connections
			record["connections_udp"] = *p.ConnectionsUdp
			record["connections_tcp"] = *p.Connections - *p.ConnectionsUdp
		}
		out = append(out, record)
	}
	return out
}

// PUBLIC_PING_RECORDS_PLACEHOLDER

func publicGetPingRecords(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID     string `json:"uuid"`
		TaskID   string `json:"task_id"`
		Hours    string `json:"hours"`
		MaxCount int    `json:"max_count"`
	}
	req.BindParams(&params)
	if params.UUID == "" && params.TaskID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID or task_id is required", nil)
	}
	isLogin := isLoginFromCtx(ctx)

	type recordsResp struct {
		TaskId uint      `json:"task_id,omitempty"`
		Time   time.Time `json:"time"`
		Value  int       `json:"value"`
		Client string    `json:"client,omitempty"`
	}
	type clientBasicInfo struct {
		Client string  `json:"client"`
		Loss   float64 `json:"loss"`
		Min    int     `json:"min"`
		Max    int     `json:"max"`
	}
	type resp struct {
		Count     int               `json:"count"`
		BasicInfo []clientBasicInfo `json:"basic_info,omitempty"`
		Records   []recordsResp     `json:"records"`
		Tasks     []map[string]any  `json:"tasks,omitempty"`
	}

	hiddenMap := map[string]bool{}
	response := &resp{Count: 0, Records: []recordsResp{}}

	if !isLogin {
		var hiddenClients []models.Client
		db := dbcore.GetDBInstance()
		_ = db.Select("uuid").Where("hidden = ?", true).Find(&hiddenClients).Error
		for _, cli := range hiddenClients {
			hiddenMap[cli.UUID] = true
		}
		if params.UUID != "" && hiddenMap[params.UUID] {
			return response, nil // 对尝试获取隐藏 uuid 返回空
		}
	}

	hours := params.Hours
	if hours == "" {
		hours = "4"
	}
	hoursInt, err := strconv.Atoi(hours)
	if err != nil {
		hoursInt = 4
	}
	endTime := time.Now().UTC()
	startTime := endTime.Add(-time.Duration(hoursInt) * time.Hour)

	taskId := -1
	if params.TaskID != "" {
		taskId, err = strconv.Atoi(params.TaskID)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Invalid task_id parameter", nil)
		}
	}

	recs, err := metricstore.GetPingRecords(ctx, params.UUID, taskId, startTime, endTime)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping records: "+err.Error(), nil)
	}

	// Filter before sampling and statistics so hidden clients cannot affect
	// public loss/latency summaries or consume the visible response budget.
	if !isLogin {
		recs = visiblePingRecords(recs, hiddenMap)
	}
	displayRecs := recs
	if params.MaxCount > 0 && len(recs) > params.MaxCount {
		displayRecs = tasks.SamplePingRecordsByTask(recs, params.MaxCount)
	}
	for _, r := range displayRecs {
		if r.Client != "" && !isLogin && hiddenMap[r.Client] {
			continue
		}
		response.Records = append(response.Records, recordsResp{Time: r.Time.UTC(), Value: r.Value, Client: r.Client, TaskId: r.TaskId})
	}

	summary := tasks.SummarizePingRecords(recs)
	if len(summary.Clients) > 0 {
		response.BasicInfo = make([]clientBasicInfo, 0, len(summary.Clients))
		for client, stats := range summary.Clients {
			if client != "" && !isLogin && hiddenMap[client] {
				continue
			}
			response.BasicInfo = append(response.BasicInfo, clientBasicInfo{Client: client, Loss: stats.LossPercent, Min: stats.Min, Max: stats.Max})
		}
	}

	if params.UUID != "" || taskId != -1 {
		pingTasks, err := tasks.GetAllPingTasks()
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping tasks: "+err.Error(), nil)
		}
		tasksList := make([]map[string]any, 0, len(pingTasks))
		for _, t := range pingTasks {
			if taskId != -1 && t.Id != uint(taskId) {
				continue
			}
			if params.UUID != "" && !t.AppliesToClient(params.UUID) {
				continue
			}
			st := summary.Tasks[t.Id]
			taskInfo := map[string]any{
				"id": t.Id, "name": t.Name, "type": t.Type, "interval": t.Interval,
				"default_on": t.DefaultOn, "loss": st.LossPercent, "min": st.Min,
				"max": st.Max, "avg": st.Avg, "total": st.Total,
			}
			if params.UUID == "" && taskId != -1 {
				taskInfo["clients"] = t.Clients
			}
			tasksList = append(tasksList, taskInfo)
		}
		response.Tasks = tasksList
	}

	response.Count = len(response.Records)
	return response, nil
}
