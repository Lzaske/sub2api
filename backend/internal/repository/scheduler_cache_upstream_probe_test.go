package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestFilterSchedulerUpstreamBillingProbeKeepsSource 守住调度缓存投影对倍率来源的
// 保留：上游分组倍率（source=newapi_group_ratio）不参与调度，守卫靠 data.source
// 判断；投影丢掉这个键时守卫失效，分组倍率会照旧改变排序与成本因子。
func TestFilterSchedulerUpstreamBillingProbeKeepsSource(t *testing.T) {
	snapshot := map[string]any{
		"status":      "ok",
		"received_at": "2026-12-09T08:00:00Z",
		"fresh_until": "2026-12-09T09:00:00Z",
		"data": map[string]any{
			"source":                   "newapi_group_ratio",
			"billing_scope":            "token",
			"resolved_rate_multiplier": 0.26,
			"peak_rate_enabled":        false,
			"group_name":               "test-group",
			"model_limits":             map[string]any{"gpt-5": 1},
		},
	}

	filtered := filterSchedulerUpstreamBillingProbe(snapshot)
	require.NotNil(t, filtered)
	data, ok := filtered["data"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "newapi_group_ratio", data["source"], "M2 守卫依赖投影后的 source")
	require.Equal(t, "token", data["billing_scope"])
	require.Equal(t, 0.26, data["resolved_rate_multiplier"])
	require.NotContains(t, data, "group_name", "投影仍只保留白名单键")

	extra := filterSchedulerExtra(map[string]any{
		service.UpstreamBillingProbeExtraKey: snapshot,
	})
	probe, ok := extra[service.UpstreamBillingProbeExtraKey].(map[string]any)
	require.True(t, ok)
	probeData, ok := probe["data"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "newapi_group_ratio", probeData["source"],
		"调度账号走的是 filterSchedulerExtra 这条真实入口")

	// sub2api 等上游的 data 本来没有 source，投影不得凭空补一个。
	plain := filterSchedulerUpstreamBillingProbe(map[string]any{
		"status": "ok",
		"data":   map[string]any{"billing_scope": "token", "resolved_rate_multiplier": 1.0},
	})
	plainData, ok := plain["data"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, plainData, "source")
}
