package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 夹具里的凭据一律是假值，绝不能用真实站点 token。
const (
	upstreamRateTestToken      = "sk-mgmt-fake-rate-9001"
	upstreamRateTestUID        = "12345"
	upstreamRateTestAccountKey = "sk-newapi-test"
)

var upstreamRateTestNow = time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC)

func upstreamRateTestPtr(value time.Time) *time.Time {
	return &value
}

func upstreamRateTestAccount(initialRate float64) *Account {
	account := upstreamNewAPIProbeTestAccount()
	account.ID = 77
	account.Status = StatusActive
	account.Credentials[upstreamNewAPIMgmtTokenCredential] = upstreamRateTestToken
	account.Credentials[upstreamNewAPIMgmtUIDCredential] = upstreamRateTestUID
	account.Credentials["api_key"] = upstreamRateTestAccountKey
	account.RateMultiplier = &initialRate
	return account
}

func upstreamRateTestService(repo *upstreamBillingProbeAccountRepo, responses ...*http.Response) (*UpstreamBillingProbeService, *httpUpstreamRecorder) {
	recorder := &httpUpstreamRecorder{responses: responses}
	svc := newUpstreamBillingProbeTestService(repo, recorder, &upstreamBillingProbeSettingRepo{})
	svc.now = func() time.Time { return upstreamRateTestNow }
	return svc, recorder
}

func upstreamRateTestSelfResponse(group string) *http.Response {
	return upstreamNewAPIProbeTestResponse(http.StatusOK, fmt.Sprintf(
		`{"success":true,"data":{"id":12345,"username":"test","group":%q,"quota":500000,"used_quota":0}}`, group))
}

func upstreamRateTestGroupsResponse(body string) *http.Response {
	return upstreamNewAPIProbeTestResponse(http.StatusOK, body)
}

func upstreamRateTestTokenEntry(key, group string) string {
	return fmt.Sprintf(`{"id":1,"name":"k","key":%q,"group":%q}`, key, group)
}

// upstreamRateTestTokensResponse 造一页 /api/token/ 响应；total 是该用户的令牌
// 总数，用它可以模拟「本页取完了但还有下一页」。
func upstreamRateTestTokensResponse(total int, entries ...string) *http.Response {
	return upstreamNewAPIProbeTestResponse(http.StatusOK, fmt.Sprintf(
		`{"success":true,"data":[%s],"total":%d}`, strings.Join(entries, ","), total))
}

// ① 令牌列表里按推理 Key 精确命中：取该条令牌自己的 group（不是用户默认分组），
// 再用分组 ratio。快照形状与 Sub2API 契约同形，前端不改也能显示。
func TestUpstreamNewAPIRateUsesTokenGroupRatio(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, recorder := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(2,
			upstreamRateTestTokenEntry("sk-other-key", "GPT pro"),
			upstreamRateTestTokenEntry(upstreamRateTestAccountKey, "国产模型")),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"desc":"国产模型","ratio":0.26},"GPT pro":{"ratio":0.095}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.Equal(t, upstreamKindNewAPI, snapshot.UpstreamKind)
	require.InDelta(t, 0.26, snapshot.Data["group_rate_multiplier"], 1e-9)
	require.InDelta(t, 0.26, snapshot.Data["resolved_rate_multiplier"], 1e-9)
	require.InDelta(t, 0.26, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.InDelta(t, 0.26, snapshot.Data["ratio"], 1e-9)
	require.Equal(t, "token", snapshot.Data["billing_scope"])
	require.Equal(t, false, snapshot.Data["peak_rate_enabled"])
	require.Equal(t, "国产模型", snapshot.Data["group_name"])
	require.Equal(t, "国产模型", snapshot.Data["group_description"])
	require.Equal(t, upstreamNewAPIRateSourceValue, snapshot.Data["source"])
	require.NotNil(t, snapshot.ReceivedAt)
	require.Equal(t, upstreamRateTestNow, *snapshot.ReceivedAt)
	require.NotNil(t, snapshot.FreshUntil)

	require.Len(t, recorder.requests, 2)
	require.Equal(t, "https://relay.example.com/api/token/?p=1&size=100", recorder.requests[0].URL.String())
	require.Equal(t, "https://relay.example.com/api/user/self/groups", recorder.requests[1].URL.String())
	require.Equal(t, "Bearer "+upstreamRateTestToken, recorder.requests[0].Header.Get("Authorization"))
	require.Equal(t, upstreamRateTestUID, recorder.requests[0].Header.Get(upstreamNewAPIMgmtHeaderUser))

	raw, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NotContains(t, string(raw), upstreamRateTestToken, "management token must never enter the snapshot")
	require.NotContains(t, string(raw), upstreamRateTestAccountKey, "the token list is plaintext; it must never enter the snapshot")
}

// ② 令牌列表没命中、用户默认分组（default）又不在 groups 列表里：倍率为 NULL
// （不是 0/1.0），余额段不受影响、也不重探。
func TestUpstreamNewAPIRateGroupMissingLeavesRateNullAndKeepsBalance(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	due := upstreamRateTestNow.Add(-time.Minute)
	balanceNext := upstreamRateTestNow.Add(30 * time.Minute)
	previous := &UpstreamBillingProbeSnapshot{
		Status:          UpstreamBillingProbeStatusOK,
		UpstreamKind:    upstreamKindNewAPI,
		NextProbeAt:     due,
		RateNextProbeAt: upstreamRateTestPtr(due),
		Balance: &UpstreamBalanceSnapshot{
			Status:        UpstreamBillingProbeStatusOK,
			Data:          map[string]any{"remaining": 10.0, "unit": "USD"},
			LastAttemptAt: upstreamRateTestNow.Add(-time.Hour),
			NextProbeAt:   &balanceNext,
		},
	}
	account.Extra = map[string]any{
		UpstreamBillingProbeEnabledExtraKey: true,
		UpstreamBillingProbeExtraKey:        previous,
	}
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, recorder := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(1, upstreamRateTestTokenEntry("sk-other-key", "GPT pro")),
		upstreamRateTestSelfResponse("default"),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"ratio":0.26},"GPT pro":{"ratio":0.095}}}`),
	)

	// 余额未到期：本次只跑倍率段，正好验证倍率失败不会连带重探余额。
	snapshot, err := svc.probeScheduledAccountWithIntervals(context.Background(), account.ID, 5, 5)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusUnsupported, snapshot.Status, "rate misses must not be recorded as failed")
	require.Nil(t, snapshot.Data, "an unavailable ratio must stay NULL, never 0 or 1.0")
	require.Contains(t, snapshot.LastError, upstreamNewAPIRateUnavailableReason)
	require.Contains(t, snapshot.LastError, "tokens=200")
	require.Contains(t, snapshot.LastError, "self=200")
	require.Contains(t, snapshot.LastError, "groups=200")
	require.NotContains(t, snapshot.LastError, upstreamRateTestAccountKey)
	require.Len(t, recorder.requests, 3, "balance is not due yet, so it must not be probed")

	require.NotNil(t, snapshot.Balance)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Balance.Status)
	require.InDelta(t, 10.0, snapshot.Balance.Data["remaining"], 1e-9)
	require.Equal(t, initialRate, *account.RateMultiplier, "rate probe must never rewrite accounts.rate_multiplier")
}

// ③ /api/token/ 401：退回 /api/user/self 的默认分组；默认分组能查到 ratio 时
// 仍然可用。
func TestUpstreamNewAPIRateTokenListFailureFallsBackToUserGroup(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, recorder := upstreamRateTestService(repo,
		upstreamNewAPIProbeTestResponse(http.StatusUnauthorized, `{"success":false,"message":"denied"}`),
		upstreamRateTestSelfResponse("vip"),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"vip":{"ratio":0.39}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.InDelta(t, 0.39, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.Equal(t, "vip", snapshot.Data["group_name"])
	require.Len(t, recorder.requests, 3)
	require.Equal(t, initialRate, *account.RateMultiplier)
}

// ③b 令牌列表与用户默认分组都取不到（401）：仍然 NULL、不写 0/1.0、不判 failed。
func TestUpstreamNewAPIRateAllLookupsFailLeavesNull(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, recorder := upstreamRateTestService(repo,
		upstreamNewAPIProbeTestResponse(http.StatusUnauthorized, `{"success":false,"message":"denied"}`),
		upstreamNewAPIProbeTestResponse(http.StatusUnauthorized, `{"success":false,"message":"denied"}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.NotEqual(t, UpstreamBillingProbeStatusFailed, snapshot.Status,
		"a missing optional ratio must not mark the account as failed")
	require.Nil(t, snapshot.Data, "no ratio means NULL, not a zero placeholder")
	require.Contains(t, snapshot.LastError, upstreamNewAPIRateUnavailableReason)
	require.Contains(t, snapshot.LastError, "tokens=401")
	require.Contains(t, snapshot.LastError, "self=401")
	require.NotContains(t, snapshot.LastError, upstreamRateTestToken)
	require.NotContains(t, snapshot.LastError, upstreamRateTestAccountKey,
		"the account inference key must never reach the error string either")
	require.Len(t, recorder.requests, 2, "no group means the groups endpoint is not called")
	require.Equal(t, initialRate, *account.RateMultiplier)
}

// ④ 分组端点 401/500：降级为 NULL 并写清 http 码，绝不写 0、绝不判 failed。
func TestUpstreamNewAPIRateGroupsFailureDegradesToNull(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("groups_%d", status), func(t *testing.T) {
			initialRate := 0.08
			account := upstreamRateTestAccount(initialRate)
			repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
			svc, _ := upstreamRateTestService(repo,
				upstreamRateTestTokensResponse(1, upstreamRateTestTokenEntry(upstreamRateTestAccountKey, "vip")),
				upstreamNewAPIProbeTestResponse(status, `{"success":false,"message":"denied"}`),
			)

			snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
			require.NoError(t, err)
			require.NotEqual(t, UpstreamBillingProbeStatusFailed, snapshot.Status,
				"a missing optional ratio must not mark the account as failed")
			require.Nil(t, snapshot.Data, "no ratio means NULL, not a zero placeholder")
			require.Contains(t, snapshot.LastError, upstreamNewAPIRateUnavailableReason)
			require.Contains(t, snapshot.LastError, fmt.Sprintf("groups=%d", status))
			require.NotContains(t, snapshot.LastError, upstreamRateTestToken)
			require.Equal(t, initialRate, *account.RateMultiplier)
		})
	}
}

// ⑤ 令牌列表分页：第一页取完但 total 还有剩余时继续取 p=2，命中即停。
func TestUpstreamNewAPIRateTokenListPagination(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}

	firstPage := make([]string, 0, upstreamNewAPITokenPageSize)
	for i := 0; i < upstreamNewAPITokenPageSize; i++ {
		firstPage = append(firstPage, upstreamRateTestTokenEntry(fmt.Sprintf("sk-other-%03d", i), "GPT pro"))
	}
	svc, recorder := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(150, firstPage...),
		upstreamRateTestTokensResponse(150, upstreamRateTestTokenEntry(upstreamRateTestAccountKey, "生图模型")),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"生图模型":{"ratio":1}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.InDelta(t, 1.0, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.Equal(t, "生图模型", snapshot.Data["group_name"])
	require.Len(t, recorder.requests, 3)
	require.Equal(t, "https://relay.example.com/api/token/?p=1&size=100", recorder.requests[0].URL.String())
	require.Equal(t, "https://relay.example.com/api/token/?p=2&size=100", recorder.requests[1].URL.String())
}

// ⑥ key 比较：两边都去掉可选的 sk- 前缀后全等，大小写敏感。
func TestUpstreamNewAPITokenKeyMatches(t *testing.T) {
	require.True(t, upstreamNewAPITokenKeyMatches("sk-abc", "abc"))
	require.True(t, upstreamNewAPITokenKeyMatches("abc", "sk-abc"))
	require.True(t, upstreamNewAPITokenKeyMatches(" sk-abc ", "sk-abc"))
	require.False(t, upstreamNewAPITokenKeyMatches("abc", "abd"))
	require.False(t, upstreamNewAPITokenKeyMatches("ABC", "abc"))
}

// ⑦ 即使账号开着倍率写回开关，new-api 分组 ratio 也只写快照、不写回
// accounts.rate_multiplier，也不记录 synced_rate_multiplier。
func TestUpstreamNewAPIRateNeverWritesBackAccountRate(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	account.Extra = map[string]any{
		UpstreamBillingRateSyncEnabledExtraKey:  true,
		UpstreamBillingGroupSyncEnabledExtraKey: true,
	}
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, _ := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(1, upstreamRateTestTokenEntry(upstreamRateTestAccountKey, "Cluade MAX")),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"Cluade MAX":{"ratio":1.2}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.InDelta(t, 1.2, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.InDelta(t, 1.2, snapshot.Data["resolved_rate_multiplier"], 1e-9)
	require.Nil(t, snapshot.SyncedRateMultiplier, "the group ratio is read-only; nothing may be synced")
	require.Equal(t, initialRate, *account.RateMultiplier, "rate sync switch must not apply to the group ratio")

	persisted := repo.accounts[account.ID]
	require.NotNil(t, persisted.RateMultiplier)
	require.Equal(t, initialRate, *persisted.RateMultiplier)
}

// ⑧ M2：new-api 分组 ratio 只展示，不参与调度/成本排序；调度回退到手工倍率。
func TestOpenAISchedulingIgnoresNewAPIUpstreamGroupRate(t *testing.T) {
	initialRate := 0.12
	account := upstreamRateTestAccount(initialRate)
	account.Extra = map[string]any{
		UpstreamBillingProbeEnabledExtraKey: true,
		UpstreamBillingProbeExtraKey: &UpstreamBillingProbeSnapshot{
			Status:       UpstreamBillingProbeStatusOK,
			UpstreamKind: upstreamKindNewAPI,
			Data: map[string]any{
				"billing_scope":             "token",
				"source":                    upstreamNewAPIRateSourceValue,
				"resolved_rate_multiplier":  0.26,
				"effective_rate_multiplier": 0.26,
			},
			ReceivedAt: upstreamRateTestPtr(upstreamRateTestNow.Add(-time.Minute)),
			FreshUntil: upstreamRateTestPtr(upstreamRateTestNow.Add(10 * time.Minute)),
		},
	}

	rate, ok := openAIFreshUpstreamBillingRate(account, upstreamRateTestNow)
	require.False(t, ok, "the new-api group ratio must not be used as a scheduling rate")
	require.Zero(t, rate)

	scheduling, ok := openAISchedulingRate(account, upstreamRateTestNow, nil)
	require.True(t, ok)
	require.InDelta(t, initialRate, scheduling, 1e-9, "scheduling must fall back to the manual rate_multiplier")
}
