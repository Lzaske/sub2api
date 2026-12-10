package service

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// loadUpstreamUsageFixture 读取 testdata 下的响应样本。全部为按契约构造的
// 合成数据：字段名、类型与精度与上游一致，金额、用量、日期与模型名均为
// 虚构值，不对应任何真实账号。
func loadUpstreamUsageFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return body
}

func TestProbeIntervalsFromSettingsFallsBackForLegacyRows(t *testing.T) {
	tests := []struct {
		name        string
		settings    *UpstreamBillingProbeSettings
		wantRate    int
		wantBalance int
	}{
		{name: "nil settings", settings: nil, wantRate: 30, wantBalance: 30},
		{name: "legacy only interval", settings: &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 60}, wantRate: 60, wantBalance: 60},
		{name: "explicit balance interval", settings: &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 60, BalanceIntervalMinutes: 10}, wantRate: 60, wantBalance: 10},
		{name: "below floor clamps", settings: &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 1, BalanceIntervalMinutes: 1}, wantRate: 5, wantBalance: 5},
		{name: "above ceiling clamps", settings: &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 2000, BalanceIntervalMinutes: 2000}, wantRate: 1440, wantBalance: 1440},
		{name: "zero interval falls back to default", settings: &UpstreamBillingProbeSettings{Enabled: true}, wantRate: 30, wantBalance: 30},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rate, balance := probeIntervalsFromSettings(tc.settings)
			require.Equal(t, tc.wantRate, rate)
			require.Equal(t, tc.wantBalance, balance)
		})
	}
}

func TestProbeIntervalsFromSettingsDoesNotMutateInput(t *testing.T) {
	settings := &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 1}
	_, _ = probeIntervalsFromSettings(settings)
	require.Equal(t, 1, settings.IntervalMinutes)
	require.Equal(t, 0, settings.BalanceIntervalMinutes)
}

func TestUpstreamBalanceProbeFollowRate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   bool
	}{
		{name: "transport failure", status: 0, want: false},
		{name: "unauthorized", status: http.StatusUnauthorized, want: false},
		{name: "forbidden", status: http.StatusForbidden, want: false},
		{name: "rate limited", status: http.StatusTooManyRequests, want: false},
		{name: "ok", status: http.StatusOK, want: true},
		{name: "server error", status: http.StatusInternalServerError, want: true},
		{name: "not found", status: http.StatusNotFound, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, upstreamBalanceProbeFollowRate(tc.status))
		})
	}
}

// 余额段的 401/403 跨轮用加长退避（与 unsupported 同档），其余失败沿用普通
// 指数退避，429 的 Retry-After 仍然优先。
func TestUpstreamBalanceFailureDelayBacksOffOnAuthErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		delay := upstreamBalanceFailureDelay(status, 30, 0)
		require.GreaterOrEqual(t, delay, 192*time.Minute)
		require.LessOrEqual(t, delay, 288*time.Minute)
	}
	// 普通失败仍是 24~36 分钟，与倍率段一致。
	delay := upstreamBalanceFailureDelay(http.StatusInternalServerError, 30, 0)
	require.GreaterOrEqual(t, delay, 24*time.Minute)
	require.LessOrEqual(t, delay, 36*time.Minute)
	// 429 的 Retry-After 优先，不受加长逻辑影响。
	require.GreaterOrEqual(t, upstreamBalanceFailureDelay(http.StatusTooManyRequests, 30, time.Hour), time.Hour)
}

// 实测结论：不带 days/start_date/end_date 也返回 200 且余额齐全，只影响
// daily_usage 的窗口长度，所以余额读取一律裸 GET。
func TestUpstreamBalanceProbeURLIsBare(t *testing.T) {
	got := upstreamBalanceProbeURL("https://example-upstream.test")
	require.Contains(t, got, "/v1/usage")
	require.NotContains(t, got, "days=")
	require.NotContains(t, got, "start_date=")
	require.NotContains(t, got, "end_date=")
	require.NotContains(t, got, "?")
}

// 合成钱包样本：balance=remaining=4210.98765432、unit=USD、planName=钱包余额、
// mode=unrestricted。落地键名必须是读取侧约定的 snake_case。
func TestParseUpstreamBalanceResponseSyntheticWallet(t *testing.T) {
	for _, name := range []string{
		"upstream-usage-synthetic-wallet.json",
		"upstream-usage-synthetic-wallet-history.json",
	} {
		t.Run(name, func(t *testing.T) {
			data, err := parseUpstreamBalanceResponse(loadUpstreamUsageFixture(t, name))
			require.NoError(t, err)

			require.Equal(t, true, data["is_valid"])
			require.Equal(t, "unrestricted", data["mode"])
			require.Equal(t, "钱包余额", data["plan_name"])
			require.Equal(t, "USD", data["unit"])
			// 上游没有 unlimited 字段：不限额由 mode=unrestricted 表达。
			require.Equal(t, true, data["unlimited"])

			// 钱包场景 remaining 与 balance 同值，两个键都写。
			remaining, ok := data["remaining"].(float64)
			require.True(t, ok)
			wallet, ok := data["wallet_balance"].(float64)
			require.True(t, ok)
			require.InDelta(t, 4210.98765432, remaining, 1e-8)
			require.InDelta(t, 4210.98765432, wallet, 1e-8)

			// 统计与未出现的可选字段一律不落库。
			for _, key := range []string{
				"daily_usage", "model_stats", "usage",
				"quota", "quota_limit", "quota_used",
				"windows", "expires_at", "key_status",
			} {
				_, has := data[key]
				require.False(t, has, "不应落库的键: %s", key)
			}
		})
	}
}

// 合成样本（非实测）：quota 限额场景，验证 quota_limit/quota_used 与
// rate_limits 窗口的映射。
func TestParseUpstreamBalanceResponseSyntheticQuota(t *testing.T) {
	data, err := parseUpstreamBalanceResponse(loadUpstreamUsageFixture(t, "upstream-usage-synthetic-quota.json"))
	require.NoError(t, err)
	require.Equal(t, "quota_limited", data["mode"])
	require.NotContains(t, data, "unlimited")
	require.Equal(t, 3.25, data["remaining"])
	require.Equal(t, 10.0, data["quota_limit"])
	require.Equal(t, 6.75, data["quota_used"])
	require.Equal(t, "2026-12-31T00:00:00Z", data["expires_at"])
	windows, ok := data["windows"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, windows, 1)
	require.Equal(t, "5h", windows[0]["window"])
	require.Equal(t, 2.0, windows[0]["limit"])
	require.Equal(t, 0.5, windows[0]["used"])
	require.Equal(t, "2026-12-09T06:00:00Z", windows[0]["reset_at"])
}

// 合成样本（非实测）：订阅制场景，验证 daily/weekly/monthly 窗口映射，
// 且限额为 0 的周窗口视为未配置。
func TestParseUpstreamBalanceResponseSyntheticSubscription(t *testing.T) {
	data, err := parseUpstreamBalanceResponse(loadUpstreamUsageFixture(t, "upstream-usage-synthetic-subscription.json"))
	require.NoError(t, err)
	require.Equal(t, "quota_limited", data["mode"])
	require.NotContains(t, data, "unlimited")
	require.Equal(t, 5.0, data["remaining"])
	require.Equal(t, "2026-06-01T00:00:00Z", data["expires_at"])
	windows, ok := data["windows"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, windows, 2)
	require.Equal(t, "daily", windows[0]["window"])
	require.Equal(t, 10.0, windows[0]["limit"])
	require.Equal(t, "monthly", windows[1]["window"])
	require.Equal(t, 40.0, windows[1]["limit"])
}

// 构造样本：不限额 Key 但仍有真实钱包余额。此时 unlimited 只是标记，
// remaining 与 wallet_balance 都应保留，页面才能显示账户余额。
func TestParseUpstreamBalanceResponseUnrestrictedKeepsWalletBalance(t *testing.T) {
	body := []byte(`{"isValid":true,"mode":"unrestricted","remaining":12.5,"unit":"USD","balance":99.25,"planName":"钱包余额"}`)
	data, err := parseUpstreamBalanceResponse(body)
	require.NoError(t, err)
	require.Equal(t, true, data["unlimited"])
	require.Equal(t, 12.5, data["remaining"])
	require.Equal(t, 99.25, data["wallet_balance"])
	require.Equal(t, "钱包余额", data["plan_name"])
}

// 旧上游用 remaining=-1 + subscription 表达「无配额」，负值占位不能落库。
func TestParseUpstreamBalanceResponseUnlimitedNegativePlaceholder(t *testing.T) {
	body := []byte(`{"isValid": true, "remaining": -1, "subscription": {}}`)
	data, err := parseUpstreamBalanceResponse(body)
	require.NoError(t, err)
	require.Equal(t, true, data["unlimited"])
	_, hasRemaining := data["remaining"]
	require.False(t, hasRemaining, "unlimited must not write a negative placeholder")
	_, hasText := data["remaining_text"]
	require.False(t, hasText)
}

// isValid=false 表示上游判 Key 无效，与响应体畸形不是同一类失败。
func TestParseUpstreamBalanceResponseInvalidKey(t *testing.T) {
	body := []byte(`{"isValid": false, "remaining": 0, "unit": "USD"}`)
	_, err := parseUpstreamBalanceResponse(body)
	require.ErrorIs(t, err, errUpstreamBalanceInvalidKey)
}

func TestParseUpstreamBalanceResponseRejectsForeignJSON(t *testing.T) {
	// 缺少 isValid 的任意 JSON 对象不能当成余额。
	_, err := parseUpstreamBalanceResponse([]byte(`{"hello": "world"}`))
	require.Error(t, err)
}

func TestParseUpstreamBalanceResponseHugeNumbersBecomeText(t *testing.T) {
	body := []byte(`{"isValid": true, "remaining": 1e11, "balance": -1e11}`)
	data, err := parseUpstreamBalanceResponse(body)
	require.NoError(t, err)
	_, hasRemaining := data["remaining"]
	require.False(t, hasRemaining)
	_, hasWallet := data["wallet_balance"]
	require.False(t, hasWallet)
	require.Equal(t, "100000000000", data["remaining_text"])
	require.Equal(t, "-100000000000", data["wallet_balance_text"])
}

func TestApplyUpstreamBalanceNumericGuardsKeepsNormalValues(t *testing.T) {
	data := map[string]any{"remaining": 3.5, "wallet_balance": 8.0}
	applyUpstreamBalanceNumericGuards(data)
	require.Equal(t, 3.5, data["remaining"])
	require.Equal(t, 8.0, data["wallet_balance"])
	_, hasText := data["remaining_text"]
	require.False(t, hasText)
}

// 不限额标记只清负值占位，不冻结真实钱包余额。
func TestApplyUpstreamBalanceNumericGuardsKeepsPositiveWalletBalanceWhenUnlimited(t *testing.T) {
	data := map[string]any{"unlimited": true, "remaining": 12.5, "wallet_balance": 12.5}
	applyUpstreamBalanceNumericGuards(data)
	require.Equal(t, 12.5, data["remaining"])
	require.Equal(t, 12.5, data["wallet_balance"])
}

func TestUpstreamBalanceSnapshotFromResultClassification(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	previous := &UpstreamBalanceSnapshot{
		Status:     UpstreamBillingProbeStatusOK,
		Data:       map[string]any{"remaining": 5.0},
		ReceivedAt: probeTimePtr(now.Add(-time.Hour)),
		FreshUntil: probeTimePtr(now.Add(time.Hour)),
	}

	t.Run("not found is unsupported", func(t *testing.T) {
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{status: http.StatusNotFound}, previous, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusUnsupported, snapshot.Status)
		require.Equal(t, "unsupported", snapshot.LastError)
		require.Equal(t, previous.Data, snapshot.Data)
		require.NotNil(t, snapshot.ReceivedAt)
	})

	t.Run("unauthorized keeps stale data", func(t *testing.T) {
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{status: http.StatusUnauthorized}, previous, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusFailed, snapshot.Status)
		require.Equal(t, "invalid_key", snapshot.LastError)
		require.Equal(t, previous.Data, snapshot.Data)
	})

	t.Run("forbidden is failed not unsupported", func(t *testing.T) {
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{status: http.StatusForbidden}, previous, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusFailed, snapshot.Status)
		require.Equal(t, "ip_forbidden", snapshot.LastError)
	})

	t.Run("isValid false maps to invalid_key", func(t *testing.T) {
		body := []byte(`{"isValid": false, "remaining": 0}`)
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{body: body, status: http.StatusOK}, previous, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusFailed, snapshot.Status)
		require.Equal(t, "invalid_key", snapshot.LastError)
	})

	t.Run("transport failure", func(t *testing.T) {
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{failure: "request_failed"}, previous, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusFailed, snapshot.Status)
		require.Equal(t, "request_failed", snapshot.LastError)
	})

	t.Run("ok without previous", func(t *testing.T) {
		body := []byte(`{"isValid": true, "remaining": 7}`)
		snapshot := upstreamBalanceSnapshotFromResult(upstreamBalanceReply{body: body, status: http.StatusOK}, nil, 10, now)
		require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
		require.Equal(t, 7.0, snapshot.Data["remaining"])
		require.NotNil(t, snapshot.FreshUntil)
		require.Equal(t, now.Add(20*time.Minute), *snapshot.FreshUntil)
	})
}

func TestUpstreamBalanceSnapshotNotDueYet(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	require.False(t, upstreamBalanceSnapshotNotDueYet(nil, now))
	require.False(t, upstreamBalanceSnapshotNotDueYet(&UpstreamBalanceSnapshot{}, now))
	future := now.Add(time.Minute)
	require.True(t, upstreamBalanceSnapshotNotDueYet(&UpstreamBalanceSnapshot{NextProbeAt: &future}, now))
	past := now.Add(-time.Minute)
	require.False(t, upstreamBalanceSnapshotNotDueYet(&UpstreamBalanceSnapshot{NextProbeAt: &past}, now))
}

func TestReconcileUpstreamBillingProbeScheduleAlignsEqualIntervals(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	next := now.Add(30 * time.Minute)
	snapshot := &UpstreamBillingProbeSnapshot{Balance: &UpstreamBalanceSnapshot{}}
	reconcileUpstreamBillingProbeSchedule(snapshot, &next, &next, 30, 30, true, true, 0)
	require.NotNil(t, snapshot.RateNextProbeAt)
	require.Equal(t, next, *snapshot.RateNextProbeAt)
	require.Equal(t, next, snapshot.NextProbeAt)
	require.Equal(t, next, *snapshot.Balance.NextProbeAt)
}

func TestReconcileUpstreamBillingProbeSchedulePicksEarliest(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	rateNext := now.Add(60 * time.Minute)
	balanceNext := now.Add(10 * time.Minute)
	snapshot := &UpstreamBillingProbeSnapshot{Balance: &UpstreamBalanceSnapshot{}}
	reconcileUpstreamBillingProbeSchedule(snapshot, &rateNext, &balanceNext, 60, 10, true, true, 0)
	require.Equal(t, rateNext, *snapshot.RateNextProbeAt)
	require.Equal(t, balanceNext, *snapshot.Balance.NextProbeAt)
	require.Equal(t, balanceNext, snapshot.NextProbeAt, "scheduler must wake for the sooner half")
}

func TestUpstreamBillingProbeFailureSnapshotRecordsRateDeadline(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	previous := &UpstreamBillingProbeSnapshot{
		Status:       UpstreamBillingProbeStatusOK,
		Data:         map[string]any{"resolved_rate_multiplier": 1.2},
		ReceivedAt:   probeTimePtr(now.Add(-time.Hour)),
		FailureCount: 1,
	}
	snapshot := upstreamBillingProbeFailureSnapshot(previous, 30, now, http.StatusUnauthorized, "invalid_key", 0, false)
	require.Equal(t, UpstreamBillingProbeStatusFailed, snapshot.Status)
	require.Equal(t, 2, snapshot.FailureCount)
	require.NotNil(t, snapshot.RateNextProbeAt, "failed rate probe still owns a deadline")
	require.Equal(t, snapshot.NextProbeAt, *snapshot.RateNextProbeAt)
	require.Equal(t, previous.Data, snapshot.Data)
}
