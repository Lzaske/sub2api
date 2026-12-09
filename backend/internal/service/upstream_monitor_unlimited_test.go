package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 「无限额度」是独立状态，筛选白名单必须接受它，否则前端选了也不生效。
func TestNormalizeUpstreamMonitorFilterAcceptsUnlimited(t *testing.T) {
	require.Equal(t, UpstreamBalanceStatusUnlimited,
		normalizeUpstreamMonitorFilter(UpstreamMonitorFilter{BalanceStatus: " unlimited "}).BalanceStatus)
	require.Equal(t, "", normalizeUpstreamMonitorFilter(UpstreamMonitorFilter{BalanceStatus: "bogus"}).BalanceStatus)
}

// 无限额度行没有有限余额，只有已用金额：usage 必须带出来给页面显示，且不能
// 参与额度告警。
func TestParseUpstreamUsageSummaryUnlimited(t *testing.T) {
	raw := `{"status":"unlimited","received_at":"2026-12-09T08:00:00Z","data":{"unit":"USD","unlimited":true,"used":2,"quota_used":2,"plan_name":"Key A"}}`
	summary := ParseUpstreamUsageSummary(raw)
	require.NotNil(t, summary)
	require.Equal(t, "unlimited", summary.Status)
	require.Equal(t, true, summary.Unlimited)
	require.NotNil(t, summary.Used)
	require.InDelta(t, 2, *summary.Used, 1e-6)
	require.Nil(t, summary.Remaining)
	require.Equal(t, "Key A", summary.PlanName)

	now := time.Now()
	snapshots := []UpstreamProbeSnapshot{{
		AccountID: 42,
		Usage:     summary,
	}}
	rules := map[int64]UpstreamAlertRule{42: {AccountID: 42, UsageMinPct: 80, Enabled: true}}
	alerts := buildUpstreamUsageAlerts(snapshots, rules, now)
	require.Empty(t, alerts, "an unlimited plan has no quota to fall low")
}

// 新鲜窗口过期后，unlimited 与 ok 一样只能降级为 stale，不能永远显示为当前。
func TestUpstreamMonitorAccountFinalizeUnlimitedGoesStale(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)

	stale := &UpstreamMonitorAccount{BalanceStatus: UpstreamBalanceStatusUnlimited, BalanceFreshTo: &past}
	stale.finalize(now)
	require.Equal(t, UpstreamBalanceStatusStale, stale.BalanceStatus)

	fresh := &UpstreamMonitorAccount{BalanceStatus: UpstreamBalanceStatusUnlimited, BalanceFreshTo: &future}
	fresh.finalize(now)
	require.Equal(t, UpstreamBalanceStatusUnlimited, fresh.BalanceStatus)
}
