package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Scenario: 自动化探测里倍率到期、余额还没到期，本轮快照由倍率段新建，
// 只带倍率结果。此时必须把上一轮已识别的 upstream_kind 带回来，否则一次
// 「只跑倍率」的探测就会把 new-api 站点显示成未识别。
func TestUpstreamBillingProbeKeepsUpstreamKindWhenBalanceNotDue(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 9, 3, 0, 0, 0, time.UTC)
	rateDue := fixedNow.Add(-2 * time.Minute)
	balanceNext := fixedNow.Add(20 * time.Minute)

	previous := &UpstreamBillingProbeSnapshot{
		Status:          UpstreamBillingProbeStatusOK,
		UpstreamKind:    upstreamKindNewAPI,
		ReceivedAt:      probeTimePtr(fixedNow.Add(-30 * time.Minute)),
		FreshUntil:      probeTimePtr(fixedNow.Add(30 * time.Minute)),
		LastAttemptAt:   fixedNow.Add(-30 * time.Minute),
		NextProbeAt:     rateDue,
		RateNextProbeAt: &rateDue,
		Balance: &UpstreamBalanceSnapshot{
			Status:        UpstreamBillingProbeStatusOK,
			Data:          map[string]any{"remaining": 1.5, "unit": "USD", "is_valid": true},
			ReceivedAt:    probeTimePtr(fixedNow.Add(-30 * time.Minute)),
			FreshUntil:    probeTimePtr(fixedNow.Add(30 * time.Minute)),
			LastAttemptAt: fixedNow.Add(-30 * time.Minute),
			NextProbeAt:   &balanceNext,
		},
	}
	raw, err := json.Marshal(previous)
	require.NoError(t, err)
	var storedSnapshot any
	require.NoError(t, json.Unmarshal(raw, &storedSnapshot))

	account := &Account{
		ID:          21,
		Name:        "newapi-relay",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-kind", "base_url": "https://relay.example/v1"},
		Extra: map[string]any{
			UpstreamBillingProbeEnabledExtraKey: true,
			UpstreamBillingProbeExtraKey:        storedSnapshot,
		},
	}
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       upstreamBillingProbeValidBody(),
	}}
	svc := newUpstreamBillingProbeTestService(repo, upstream, &upstreamBillingProbeSettingRepo{})
	svc.now = func() time.Time { return fixedNow }

	snapshot, err := svc.probeScheduledAccountWithIntervals(context.Background(), account.ID, 24, 24)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.Equal(t, upstreamKindNewAPI, snapshot.UpstreamKind, "balance segment was skipped, the kind must survive")
	require.NotNil(t, snapshot.Balance)
	require.Equal(t, 1.5, snapshot.Balance.Data["remaining"])
	require.Equal(t, 1, len(upstream.requests), "only the rate endpoint is due in this round")
}
