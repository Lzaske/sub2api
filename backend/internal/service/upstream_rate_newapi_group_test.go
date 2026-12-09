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

// upstreamRateTestMaskedKey 按 new-api 的掩码口径（去 sk- 后保留前 4 + 后 4，中间
// 固定 4 颗星）从账号 Key 派生一条掩码 key，测试不硬编码任何字面 key。
func upstreamRateTestMaskedKey(accountKey string) string {
	plain := strings.TrimPrefix(accountKey, "sk-")
	return plain[:upstreamNewAPITokenMaskEdge] + "****" +
		plain[len(plain)-upstreamNewAPITokenMaskEdge:]
}

// upstreamRateTestMaskedKeyWithPrefix 造一条前缀被换掉的掩码 key（首尾必有一个对不上）。
func upstreamRateTestMaskedKeyWithPrefix(accountKey, prefix string) string {
	plain := strings.TrimPrefix(accountKey, "sk-")
	return prefix + "****" + plain[len(plain)-upstreamNewAPITokenMaskEdge:]
}

// ⑥b 掩码 key（new-api 返回 sk-99wj****7s9Q 之类）：前 4 + 后 4 可见、中间全星号，
// 且与账号推理 Key 的首尾对得上，才算可能命中。
func TestUpstreamNewAPITokenKeyMaskMatches(t *testing.T) {
	const plain = "99wj0123456789abcdefghij7s9Q"
	require.True(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, upstreamRateTestMaskedKey(plain)))
	require.True(t, upstreamNewAPITokenKeyMaskMatches(plain, upstreamRateTestMaskedKey(plain)))
	// 前缀或后缀对不上：判未命中。
	require.False(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, "88wj****"+plain[len(plain)-4:]))
	require.False(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, plain[:4]+"****8s9Q"))
	// 下游是明文（不含 *）：掩码分支不参与。
	require.False(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, "sk-"+plain))
	// 账号 Key 自己带 *：拒绝，不猜。
	require.False(t, upstreamNewAPITokenKeyMaskMatches(upstreamRateTestMaskedKey(plain), upstreamRateTestMaskedKey(plain)))
	// 中间不是纯星号（不是合法掩码）：拒绝。
	require.False(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, plain[:4]+"12**"+plain[len(plain)-4:]))
	// 可见位不足前 4 + 后 4：拒绝。
	require.False(t, upstreamNewAPITokenKeyMaskMatches("sk-"+plain, plain[:3]+"****"+plain[len(plain)-3:]))
}

// ⑥c 掩码站点端到端：令牌列表只给掩码 key，全等必然失败；唯一掩码命中时取该条
// 令牌自己的分组与 ratio（实测 zzone 口径）。
func TestUpstreamNewAPIRateUsesMaskedTokenGroupRatio(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, recorder := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(2,
			upstreamRateTestTokenEntry("sk-other-key", "GPT pro"),
			upstreamRateTestTokenEntry("sk-"+upstreamRateTestMaskedKey(upstreamRateTestAccountKey), "国产模型")),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"ratio":0.26},"GPT pro":{"ratio":0.095}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.Equal(t, "国产模型", snapshot.Data["group_name"])
	require.InDelta(t, 0.26, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.Len(t, recorder.requests, 2)
	require.Equal(t, initialRate, *account.RateMultiplier)

	raw, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NotContains(t, string(raw), upstreamRateTestAccountKey, "the masked key must never enter the snapshot")
}

// ⑥d 掩码命中多个：掩码只暴露首尾，区分度不够时必须判未命中，退回用户默认分组
// （这里默认分组不在 groups 里 → 倍率保持 NULL、错误串口径不变）。
func TestUpstreamNewAPIRateAmbiguousMaskedTokensLeaveRateNull(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	masked := "sk-" + upstreamRateTestMaskedKey(upstreamRateTestAccountKey)
	svc, _ := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(2,
			upstreamRateTestTokenEntry(masked, "国产模型"),
			upstreamRateTestTokenEntry(masked, "GPT pro")),
		upstreamRateTestSelfResponse("default"),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"ratio":0.26},"GPT pro":{"ratio":0.095}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusUnsupported, snapshot.Status)
	require.Nil(t, snapshot.Data, "an ambiguous mask must never pick a group")
	require.Contains(t, snapshot.LastError, upstreamNewAPIRateUnavailableReason)
	require.NotContains(t, snapshot.LastError, upstreamRateTestAccountKey)
	require.Equal(t, initialRate, *account.RateMultiplier)
}

// ⑥e 掩码但前缀对不上：判未命中（不能因为「都是掩码」就放行），退回用户默认分组。
func TestUpstreamNewAPIRateMaskedPrefixMismatchFallsBack(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, _ := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(1,
			upstreamRateTestTokenEntry("sk-"+upstreamRateTestMaskedKeyWithPrefix(upstreamRateTestAccountKey, "zzzz"), "国产模型")),
		upstreamRateTestSelfResponse("vip"),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"ratio":0.26},"vip":{"ratio":0.39}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.Equal(t, "vip", snapshot.Data["group_name"], "a mask that cannot match must fall back to the user group")
	require.InDelta(t, 0.39, snapshot.Data["effective_rate_multiplier"], 1e-9)
	require.Equal(t, initialRate, *account.RateMultiplier)
}

// ⑥f 明文站点行为完全不变：列表里给明文 key 时仍走全等快路径，不受掩码分支影响。
func TestUpstreamNewAPIRatePlaintextTokenStillExactMatches(t *testing.T) {
	initialRate := 0.08
	account := upstreamRateTestAccount(initialRate)
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc, _ := upstreamRateTestService(repo,
		upstreamRateTestTokensResponse(2,
			upstreamRateTestTokenEntry("sk-"+upstreamRateTestMaskedKey(upstreamRateTestAccountKey), "国产模型"),
			upstreamRateTestTokenEntry(upstreamRateTestAccountKey, "GPT pro")),
		upstreamRateTestGroupsResponse(`{"success":true,"data":{"国产模型":{"ratio":0.26},"GPT pro":{"ratio":0.095}}}`),
	)

	snapshot, err := svc.ProbeAccount(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, UpstreamBillingProbeStatusOK, snapshot.Status)
	require.Equal(t, "GPT pro", snapshot.Data["group_name"], "plaintext exact match wins immediately")
	require.InDelta(t, 0.095, snapshot.Data["effective_rate_multiplier"], 1e-9)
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
