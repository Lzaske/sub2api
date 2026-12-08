package dto

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUsageLogFromInflight_EstimatedTokenCost(t *testing.T) {
	now := time.Now()
	row := service.UsageInflightSnapshot{
		RequestID:           "req-1",
		UserID:              1,
		APIKeyID:            2,
		GroupID:             3,
		Model:               "claude-sonnet-4-5",
		StartedAt:           now.Add(-time.Second),
		InputTokens:         18,
		OutputTokens:        40,
		ReservedAmount:      0.001623204,
		RateMultiplier:      0.3,
		InputPricePerToken:  2.2e-7,
		OutputPricePerToken: 6.6e-7,
		TokenPriced:         true,
	}

	log := UsageLogFromInflight(row, now)
	require.True(t, log.Inflight)
	require.True(t, log.CostIsEstimate)
	require.InDelta(t, 0.001623204, log.ReservedAmount, 1e-12)
	require.InDelta(t, 0.3, log.RateMultiplier, 1e-12)

	wantTotal := 18*2.2e-7 + 40*6.6e-7
	require.InDelta(t, wantTotal, log.TotalCost, 1e-15)
	require.InDelta(t, wantTotal*0.3, log.ActualCost, 1e-15)
	require.Less(t, log.ActualCost, log.ReservedAmount, "展示费用不应再等于预留上限")
}

func TestUsageLogFromInflight_NonTokenFallsBackToReserved(t *testing.T) {
	now := time.Now()
	row := service.UsageInflightSnapshot{
		RequestID:      "req-2",
		UserID:         1,
		Model:          "gpt-image-1",
		StartedAt:      now,
		ReservedAmount: 0.6,
		RateMultiplier: 0.3,
	}

	log := UsageLogFromInflight(row, now)
	require.True(t, log.Inflight)
	require.False(t, log.CostIsEstimate)
	require.Zero(t, log.TotalCost)
	require.Zero(t, log.ActualCost)
	require.InDelta(t, 0.6, log.ReservedAmount, 1e-12)
}
