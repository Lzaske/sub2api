package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// upstreamSampleSnapshot 构造一个「余额探测成功」的快照。BalanceStatus 必须是
// ok，否则采样阶段会先按状态跳过，测不到数值判定本身。
func upstreamSampleSnapshot(accountID int64, balanceText, rateText string, unlimited bool) UpstreamProbeSnapshot {
	return UpstreamProbeSnapshot{
		AccountID:     accountID,
		BalanceStatus: UpstreamBalanceStatusOK,
		BalanceText:   balanceText,
		Unit:          "USD",
		RateText:      rateText,
		Unlimited:     unlimited,
	}
}

// 采样规则：0 与真实透支都要写，不限额 Key 的负值占位与 >= 1e11 才跳过。
// buildUpstreamSampleWrites 是纯函数，now 由调用方传入，这里不连库也不读时钟。
func TestBuildUpstreamSampleWritesBalanceSamplingRules(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("unlimited key still samples a real wallet balance", func(t *testing.T) {
		writes := buildUpstreamSampleWrites(
			[]UpstreamProbeSnapshot{upstreamSampleSnapshot(1, "4210.98765432", "", true)},
			nil,
			now,
		)
		require.Len(t, writes, 1)
		require.True(t, writes[0].HasBalance)
		require.InDelta(t, 4210.98765432, writes[0].Balance, 1e-9)
		require.NotNil(t, writes[0].SampledAt, "首次采样必须落一行样本")
	})

	t.Run("zero balance is sampled so balance_depleted can fire", func(t *testing.T) {
		writes := buildUpstreamSampleWrites(
			[]UpstreamProbeSnapshot{upstreamSampleSnapshot(2, "0", "", true)},
			nil,
			now,
		)
		require.Len(t, writes, 1)
		require.True(t, writes[0].HasBalance)
		require.Equal(t, 0.0, writes[0].Balance)
		require.NotNil(t, writes[0].SampledAt)

		alerts := buildUpstreamAlerts(writes, map[int64]UpstreamAlertRule{
			2: {AccountID: 2, Threshold: 3, Unit: "USD", Enabled: true},
		})
		require.Len(t, alerts, 1)
		require.Equal(t, UpstreamAlertKindBalanceDepleted, alerts[0].Kind)
	})

	t.Run("unlimited negative placeholder is not sampled", func(t *testing.T) {
		writes := buildUpstreamSampleWrites(
			[]UpstreamProbeSnapshot{upstreamSampleSnapshot(3, "-1", "", true)},
			nil,
			now,
		)
		require.Empty(t, writes)
	})

	t.Run("real overdraft of a limited key is sampled", func(t *testing.T) {
		writes := buildUpstreamSampleWrites(
			[]UpstreamProbeSnapshot{upstreamSampleSnapshot(4, "-12.5", "", false)},
			nil,
			now,
		)
		require.Len(t, writes, 1)
		require.True(t, writes[0].HasBalance)
		require.Equal(t, -12.5, writes[0].Balance)

		alerts := buildUpstreamAlerts(writes, map[int64]UpstreamAlertRule{
			4: {AccountID: 4, Threshold: 3, Unit: "USD", Enabled: true},
		})
		require.NotEmpty(t, alerts)
		require.Equal(t, UpstreamAlertKindBalanceDepleted, alerts[0].Kind)
	})

	t.Run("value at the numeric ceiling is not sampled", func(t *testing.T) {
		writes := buildUpstreamSampleWrites(
			[]UpstreamProbeSnapshot{upstreamSampleSnapshot(5, "100000000000", "", false)},
			nil,
			now,
		)
		require.Empty(t, writes)
	})
}

// 余额被跳过时，倍率发生变化仍要产生 rate 行：两条通道互不影响。
func TestBuildUpstreamSampleWritesKeepsRateRowWhenBalanceSkipped(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	lastRate := 1.0
	states := map[int64]UpstreamMonitorState{
		6: {LastRate: &lastRate},
	}
	writes := buildUpstreamSampleWrites(
		[]UpstreamProbeSnapshot{upstreamSampleSnapshot(6, "-1", "1.25", true)},
		states,
		now,
	)
	require.Len(t, writes, 1)
	require.False(t, writes[0].HasBalance)
	require.True(t, writes[0].HasRate)
	require.Equal(t, 1.25, writes[0].Rate)
	require.True(t, writes[0].RateChanged)
	require.NotNil(t, writes[0].PreviousRate)
	require.Equal(t, 1.0, *writes[0].PreviousRate)
}
