package jsonrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func init() {
	regMeta("listMetricDefinitions", listMetricDefinitionsHandler, rpc.MethodMeta{
		Summary: "List metric definitions and retention policies",
		Returns: "MetricDefinition[]",
	})
	regMeta("updateMetricDefinition", adminUpdateMetricDefinition, rpc.MethodMeta{
		Summary: "Update a metric definition",
		Params: []rpc.ParamMeta{
			{Name: "name", Type: "string", Required: true, Description: "Metric definition name"},
			{Name: "retention_days", Type: "integer", Required: true, Description: "Retention window in days (0 deletes metric data)"},
		},
		Returns: "MetricDefinition",
	})
	regMeta("getMetricMigrationStatus", adminGetMetricMigrationStatus, rpc.MethodMeta{
		Summary: "Get metrics store migration status (SQLite -> MySQL/PostgreSQL)",
		Returns: "MetricMigrationStatus",
	})
	regMeta("startMetricMigration", adminStartMetricMigration, rpc.MethodMeta{
		Summary: "Start migrating metrics data from source SQLite to the current MySQL/PostgreSQL target",
		Returns: "MetricMigrationStatus",
	})
	regMeta("cancelMetricMigration", adminCancelMetricMigration, rpc.MethodMeta{
		Summary: "Cancel the currently running metrics store migration",
		Returns: "MetricMigrationStatus",
	})
}

type metricDefinitionResponse struct {
	Name          string            `json:"name"`
	Description   any               `json:"description,omitempty"`
	Type          string            `json:"type"`
	Unit          string            `json:"unit,omitempty"`
	RetentionDays int               `json:"retention_days"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

func toMetricDefinitionResponse(def metricstore.Definition) metricDefinitionResponse {
	var desc any = ""
	if trimmed := strings.TrimSpace(def.Description); trimmed != "" {
		desc = def.Description
		var dict map[string]string
		if err := json.Unmarshal([]byte(trimmed), &dict); err == nil && len(dict) > 0 {
			desc = dict
		}
	}
	return metricDefinitionResponse{
		Name: def.Name, Description: desc, Type: string(def.Type), Unit: def.Unit,
		RetentionDays: def.RetentionDays, Metadata: def.Metadata,
		CreatedAt: def.CreatedAt, UpdatedAt: def.UpdatedAt,
	}
}

func listMetricDefinitionsHandler(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	store := metricstore.GetStore()
	if store == nil {
		return nil, rpc.MakeError(rpc.InternalError, "metric store not initialized", nil)
	}
	defs, err := store.ListMetrics(ctx)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list metric definitions: "+err.Error(), nil)
	}
	out := make([]metricDefinitionResponse, len(defs))
	for i, def := range defs {
		out[i] = toMetricDefinitionResponse(def)
	}
	return out, nil
}

func adminUpdateMetricDefinition(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Name          string `json:"name"`
		RetentionDays int    `json:"retention_days"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	params.Name = strings.TrimSpace(params.Name)
	if params.Name == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "name is required", nil)
	}
	if params.RetentionDays < 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "retention_days must be a non-negative integer", nil)
	}
	store := metricstore.GetStore()
	if store == nil {
		return nil, rpc.MakeError(rpc.InternalError, "metric store not initialized", nil)
	}
	prev, prevErr := store.GetMetric(ctx, params.Name)
	def, err := store.UpdateMetricRetention(ctx, params.Name, params.RetentionDays)
	if errors.Is(err, metricstore.ErrNotFound) {
		return nil, rpc.MakeError(rpc.InvalidParams, "metric not found: "+params.Name, nil)
	}
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to update metric definition: "+err.Error(), nil)
	}
	if params.RetentionDays == 0 {
		metricstore.DeleteMetricDataAsync(params.Name)
	}

	actor, ip := auditActor(ctx)
	desc := fmt.Sprintf("retention_days=%d", params.RetentionDays)
	if prevErr == nil {
		desc = fmt.Sprintf("retention_days=%d -> %d", prev.RetentionDays, params.RetentionDays)
	}
	level, note := "info", ""
	if params.RetentionDays == 0 {
		level, note = "warn", " (purging historical data)"
	}
	auditlog.Log(ip, actor, fmt.Sprintf("Update metric definition: name=%s, %s%s", params.Name, desc, note), level)
	return toMetricDefinitionResponse(def), nil
}

func adminGetMetricMigrationStatus(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	p := metricstore.GetStoreMigrationProgress()
	status := p.Status
	if status == "" {
		status = "idle"
	}
	return map[string]any{
		"status": status, "is_running": metricstore.IsStoreMigrationRunning(),
		"source_driver": p.SourceDriver, "source_dsn": p.SourceDSN,
		"target_driver": p.TargetDriver, "target_dsn": p.TargetDSN,
		"total_metrics": p.TotalMetrics, "metrics_done": p.MetricsDone,
		"current_metric": p.CurrentMetric, "migrated_points": p.MigratedPoints,
		"start_time": p.StartTime, "end_time": p.EndTime, "error": p.Error,
	}, nil
}

func adminStartMetricMigration(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		SourceDriver string `json:"source_driver"`
		SourceDSN    string `json:"source_dsn"`
	}
	req.BindParams(&params)
	if err := metricstore.StartStoreMigration(strings.TrimSpace(params.SourceDriver), strings.TrimSpace(params.SourceDSN)); err != nil {
		return nil, rpc.MakeError(rpc.InvalidRequest, err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	p := metricstore.GetStoreMigrationProgress()
	auditlog.Log(ip, actor, fmt.Sprintf("Start metrics store migration: source=%s(%s) -> target=%s(%s)",
		p.SourceDriver, p.SourceDSN, p.TargetDriver, p.TargetDSN), "info")
	return map[string]any{"status": "started", "message": "Metrics store migration started in background"}, nil
}

func adminCancelMetricMigration(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	before := metricstore.GetStoreMigrationProgress()
	if err := metricstore.CancelStoreMigration(); err != nil {
		return nil, rpc.MakeError(rpc.InvalidRequest, err.Error(), nil)
	}
	actor, ip := auditActor(ctx)
	auditlog.Log(ip, actor, fmt.Sprintf("Cancel metrics store migration: source=%s -> target=%s, metrics=%d/%d, migrated_points=%d",
		before.SourceDriver, before.TargetDriver, before.MetricsDone, before.TotalMetrics, before.MigratedPoints), "warn")
	return map[string]any{"status": "canceled", "message": "Metrics store migration canceled. It can be safely restarted."}, nil
}
