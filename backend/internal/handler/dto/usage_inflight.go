package dto

import (
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UsageLogFromInflight 把还在跑的请求变成列表行。
// 费用按已观测 token 与预约时采集的计价基准实时估算（与结算同一计费内核）：
// ActualCost = 标准价 × 真实倍率，TotalCost = 标准价，CostIsEstimate=true。
// 图片/视频/按次/语音等没有 token 基准时费用保持 0、CostIsEstimate=false，
// 由前端回落展示 ReservedAmount（余额预留上限，非最终价格）。
func UsageLogFromInflight(row service.UsageInflightSnapshot, now time.Time) UsageLog {
	duration := int(now.Sub(row.StartedAt).Milliseconds())
	if duration < 0 {
		duration = 0
	}
	requestType := "sync"
	if row.WebSocket {
		requestType = "ws_v2"
	} else if row.Stream {
		requestType = "stream"
	}
	var groupID *int64
	if row.GroupID > 0 {
		id := row.GroupID
		groupID = &id
	}
	rateMultiplier := row.RateMultiplier
	if rateMultiplier <= 0 {
		rateMultiplier = 1
	}
	totalCost, actualCost, costIsEstimate := service.EstimateInflightDisplayCost(row)
	log := UsageLog{
		ID:             service.InflightUsageRowID(row.RequestID),
		UserID:         row.UserID,
		APIKeyID:       row.APIKeyID,
		AccountID:      row.AccountID,
		RequestID:      row.RequestID,
		Model:          row.Model,
		GroupID:        groupID,
		InputTokens:    row.InputTokens,
		OutputTokens:   row.OutputTokens,
		ActualCost:     actualCost,
		TotalCost:      totalCost,
		RateMultiplier: rateMultiplier,
		ReservedAmount: row.ReservedAmount,
		CostIsEstimate: costIsEstimate,
		Stream:         row.Stream,
		OpenAIWSMode:   row.WebSocket,
		RequestType:    requestType,
		DurationMs:     &duration,
		FirstTokenMs:   row.FirstTokenMs,
		Inflight:       true,
		CreatedAt:      row.StartedAt,
	}
	if row.Email != "" {
		log.User = &User{ID: row.UserID, Email: row.Email}
	}
	if row.APIKeyID > 0 || row.APIKeyName != "" {
		log.APIKey = &APIKey{ID: row.APIKeyID, Name: row.APIKeyName}
	}
	if groupID != nil {
		log.Group = &Group{ID: row.GroupID, Name: row.GroupName}
	}
	if row.ReasoningEffort != "" {
		effort := row.ReasoningEffort
		log.ReasoningEffort = &effort
	}
	if row.InboundEndpoint != "" {
		endpoint := row.InboundEndpoint
		log.InboundEndpoint = &endpoint
	}
	if row.IPAddress != "" {
		addr := row.IPAddress
		log.IPAddress = &addr
	}
	return log
}

// AdminUsageLogFromInflight 管理员看到同一条在途记录，并带上用户邮箱。
func AdminUsageLogFromInflight(row service.UsageInflightSnapshot, now time.Time) AdminUsageLog {
	log := AdminUsageLog{
		UsageLog: UsageLogFromInflight(row, now),
	}
	if row.AccountID > 0 {
		log.Account = &AccountSummary{ID: row.AccountID, Name: row.AccountName}
	}
	if row.UpstreamEndpoint != "" {
		endpoint := row.UpstreamEndpoint
		log.UpstreamEndpoint = &endpoint
	}
	return log
}
