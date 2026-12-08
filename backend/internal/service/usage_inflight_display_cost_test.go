//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEstimateInflightDisplayCost(t *testing.T) {
	snap := UsageInflightSnapshot{
		TokenPriced:         true,
		RateMultiplier:      0.3,
		InputPricePerToken:  2.2e-7,
		OutputPricePerToken: 6.6e-7,
		InputTokens:         18,
		OutputTokens:        40,
	}
	total, actual, ok := EstimateInflightDisplayCost(snap)
	require.True(t, ok)
	wantTotal := 18*2.2e-7 + 40*6.6e-7
	require.InDelta(t, wantTotal, total, 1e-15)
	require.InDelta(t, wantTotal*0.3, actual, 1e-15)

	// 输出 token 增长时线性增长：展示金额跟随已观测 token，而不是 max_tokens 上限。
	snap.OutputTokens = 80
	total2, actual2, ok := EstimateInflightDisplayCost(snap)
	require.True(t, ok)
	require.InDelta(t, wantTotal+40*6.6e-7, total2, 1e-15)
	require.InDelta(t, total2*0.3, actual2, 1e-15)

	// 图片/视频/按次/语音没有 token 基准 → 回落预留上限。
	snap.TokenPriced = false
	_, _, ok = EstimateInflightDisplayCost(snap)
	require.False(t, ok)

	// 没有真实倍率时不做估算。
	snap.TokenPriced = true
	snap.RateMultiplier = 0
	_, _, ok = EstimateInflightDisplayCost(snap)
	require.False(t, ok)
}

func TestInflightReservationCarriesDisplayBasis(t *testing.T) {
	basis := InflightDisplayCostBasis{
		RateMultiplier:      0.3,
		InputPricePerToken:  1e-6,
		OutputPricePerToken: 2e-6,
		TokenPriced:         true,
	}
	res := &InflightReservation{amount: 0.5, displayBasis: basis}
	require.InDelta(t, 0.5, res.Amount(), 0)
	require.Equal(t, basis, res.DisplayCostBasis())

	var nilRes *InflightReservation
	require.Zero(t, nilRes.Amount())
	require.Equal(t, InflightDisplayCostBasis{}, nilRes.DisplayCostBasis())
}

func TestInflightEstimateDetail_DisplayBasisMatchesSettlement(t *testing.T) {
	groupID := int64(11)
	search := 1000.0
	group := &Group{ID: groupID, Platform: PlatformAnthropic, RateMultiplier: 0.3, SearchPricePer1k: &search}
	svc := newInflightEstimateGateway(t, nil)
	apiKey := &APIKey{User: &User{ID: 1}, GroupID: &groupID, Group: group}

	// 预留上限仍按 (body/4 输入 + max_tokens 输出) 估算；展示只取未乘倍率单价。
	est, priced := svc.EstimateInflightReservationDetail(context.Background(), apiKey, InflightEstimateRequest{
		Model: "claude-sonnet-4-5", BodyBytes: 72, MaxTokens: 800,
	})
	require.True(t, priced)
	require.Greater(t, est.Amount, 0.0, "预留上限仍按 max_tokens 估算")
	require.True(t, est.Display.TokenPriced)
	require.InDelta(t, 0.3, est.Display.RateMultiplier, 1e-12)

	snap := UsageInflightSnapshot{
		TokenPriced:         est.Display.TokenPriced,
		RateMultiplier:      est.Display.RateMultiplier,
		InputPricePerToken:  est.Display.InputPricePerToken,
		OutputPricePerToken: est.Display.OutputPricePerToken,
		InputTokens:         18,
		OutputTokens:        40,
	}
	displayTotal, displayActual, ok := EstimateInflightDisplayCost(snap)
	require.True(t, ok)

	// 与结算同口径：同模型、同已观测 token、同真实倍率。
	settled, err := svc.billingService.CalculateCostWithServiceTier(
		"claude-sonnet-4-5", UsageTokens{InputTokens: 18, OutputTokens: 40}, 0.3, "",
	)
	require.NoError(t, err)
	require.InDelta(t, settled.ActualCost, displayActual, 1e-12)
	require.InDelta(t, settled.TotalCost, displayTotal, 1e-12)

	// 非 token 口径（按次）不提供 token 基准，展示回落预留上限。
	est, priced = svc.EstimateInflightReservationDetail(context.Background(), apiKey, InflightEstimateRequest{
		Model: "grok-web-search", Kind: InflightEstimatePerRequest, SearchCalls: 1,
	})
	require.True(t, priced)
	require.False(t, est.Display.TokenPriced)
}
