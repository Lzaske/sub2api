package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func upstreamNewAPIProbeTestResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func upstreamNewAPIProbeTestService(responses ...*http.Response) (*UpstreamBillingProbeService, *httpUpstreamRecorder) {
	recorder := &httpUpstreamRecorder{responses: responses}
	svc := newUpstreamBillingProbeTestService(&upstreamBillingProbeAccountRepo{}, recorder, &upstreamBillingProbeSettingRepo{})
	return svc, recorder
}

func upstreamNewAPIProbeTestAccount() *Account {
	return &Account{
		ID:          42,
		Name:        "newapi-relay",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-newapi-test",
			"base_url": "https://relay.example.com/v1",
		},
	}
}

const upstreamNewAPIStatusTestBody = `{"data":{"version":"v0.8.0","quota_per_unit":500000,"display_in_currency":true}}`

// token_usage 正常余额：Key 有 finite 额度，user_quota 给出账户钱包。
func TestParseUpstreamNewAPIUsageResponseNormalBalance(t *testing.T) {
	body := []byte(`{"code":true,"data":{"object":"token_usage","name":"Key A","total_granted":1000000,"total_used":500000,"total_available":500000,"unlimited_quota":false,"expires_at":0,"user_quota":{"total_available":250000,"total_used":100000}}}`)
	data, hasUserQuota, err := parseUpstreamNewAPIUsageResponse(body, 500000)
	require.NoError(t, err)
	require.True(t, hasUserQuota)
	require.Equal(t, true, data["is_valid"])
	require.Equal(t, "USD", data["unit"])
	require.Equal(t, false, data["unit_assumed"])
	require.Equal(t, 500000.0, data["quota_per_unit"])
	require.Equal(t, "Key A", data["plan_name"])
	require.Equal(t, 1.0, data["remaining"])
	require.Equal(t, 2.0, data["quota_limit"])
	require.Equal(t, 1.0, data["quota_used"])
	require.Equal(t, 0.5, data["wallet_balance"])
	require.Equal(t, 0.2, data["wallet_used"])
	require.Equal(t, "available", data["wallet_status"])
	require.NotContains(t, data, "unlimited")
}

// unlimited_quota：Key 不限额，但有 user_quota 时仍要解析账户钱包。
func TestParseUpstreamNewAPIUsageResponseUnlimited(t *testing.T) {
	body := []byte(`{"code":true,"data":{"object":"token_usage","total_granted":0,"total_used":0,"unlimited_quota":true,"user_quota":{"total_available":500000}}}`)
	data, hasUserQuota, err := parseUpstreamNewAPIUsageResponse(body, 500000)
	require.NoError(t, err)
	require.True(t, hasUserQuota)
	require.Equal(t, true, data["unlimited"])
	require.NotContains(t, data, "remaining")
	require.Equal(t, 1.0, data["wallet_balance"])
	require.Equal(t, "available", data["wallet_status"])
}

// 没有 /api/status 比例时按默认 500000 换算，并标记 unit_assumed。
func TestParseUpstreamNewAPIUsageResponseAssumedRatio(t *testing.T) {
	body := []byte(`{"code":true,"data":{"object":"token_usage","total_available":1500000}}`)
	data, _, err := parseUpstreamNewAPIUsageResponse(body, 0)
	require.NoError(t, err)
	require.Equal(t, true, data["unit_assumed"])
	require.Equal(t, 500000.0, data["quota_per_unit"])
	require.Equal(t, 3.0, data["remaining"])
}

// 非 token_usage 的 2xx 响应不能被当成余额。
func TestParseUpstreamNewAPIUsageResponseRejectsForeignJSON(t *testing.T) {
	_, _, err := parseUpstreamNewAPIUsageResponse([]byte(`{"code":true,"data":{"object":"other"}}`), 500000)
	require.Error(t, err)
	_, _, err = parseUpstreamNewAPIUsageResponse([]byte(`{"hello":"world"}`), 500000)
	require.Error(t, err)
}

// /v1/usage 404 后读 new-api token_usage，并写 kind=newapi。
func TestFetchBalanceFallsBackToNewAPITokenUsage(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"code":true,"data":{"object":"token_usage","name":"Key A","total_granted":1000000,"total_used":500000,"total_available":500000,"unlimited_quota":false,"user_quota":{"total_available":250000,"total_used":100000}}}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, 1.0, reply.data["remaining"])
	require.Equal(t, 0.5, reply.data["wallet_balance"])
	require.Equal(t, 3, len(recorder.requests), "status + token_usage only, no legacy billing when user_quota is present")
	require.Equal(t, "https://relay.example.com/api/status", recorder.requests[1].URL.String())
	require.Equal(t, "https://relay.example.com/api/usage/token/", recorder.requests[2].URL.String())
	require.Equal(t, "Bearer sk-newapi-test", recorder.requests[2].Header.Get("Authorization"))
}

// 缺 user_quota：用 legacy billing 补账户余额，Key 额度仍保留。
func TestFetchBalanceFallsBackToLegacyBillingWithoutUserQuota(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"code":true,"data":{"object":"token_usage","total_granted":1000000,"total_used":500000,"total_available":500000}}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"billing_subscription","hard_limit_usd":3.5,"access_until":0}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"list","total_usage":25}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, 1.0, reply.data["remaining"], "Key quota stays the primary balance")
	require.Equal(t, 3.25, reply.data["wallet_balance"])
	require.Equal(t, "available", reply.data["wallet_status"])
	require.Equal(t, 5, len(recorder.requests))
	require.Equal(t, "https://relay.example.com/v1/dashboard/billing/subscription", recorder.requests[3].URL.String())
	require.Equal(t, "https://relay.example.com/v1/dashboard/billing/usage", recorder.requests[4].URL.String())
}

// /v1/usage 按 Sub2API 契约作答时原路径不变，也不多发请求。
func TestFetchBalanceKeepsSub2APIUsagePath(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"isValid":true,"mode":"unrestricted","remaining":9.5,"balance":9.5,"unit":"USD","planName":"钱包余额"}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindSub2API, reply.kind)
	require.Nil(t, reply.data, "the /v1/usage body is still parsed by the snapshot path")
	require.Equal(t, 1, len(recorder.requests))
	require.Equal(t, "https://relay.example.com/v1/usage", recorder.requests[0].URL.String())
}

// token_usage 也不可用时退回 legacy 账单，并记为 openai_compatible。
func TestFetchBalanceFallsBackToLegacyBillingOnly(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"billing_subscription","hard_limit_usd":3.5,"access_until":0}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"list","total_usage":25}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindOpenAICompatible, reply.kind)
	require.Equal(t, 3.25, reply.data["remaining"])
	require.Equal(t, 5, len(recorder.requests))
}

// Key 不限额但没有 user_quota：只能证明 Key 不限，账户钱包是未知的，
// wallet_status 必须保持 forbidden，不能把「Key 不限」写成「账户不限」。
func TestParseUpstreamNewAPIUsageResponseUnlimitedKeepsWalletForbidden(t *testing.T) {
	body := []byte(`{"code":true,"data":{"object":"token_usage","total_granted":0,"total_used":0,"unlimited_quota":true}}`)
	data, hasUserQuota, err := parseUpstreamNewAPIUsageResponse(body, 500000)
	require.NoError(t, err)
	require.False(t, hasUserQuota)
	require.Equal(t, true, data["unlimited"])
	require.NotContains(t, data, "remaining")
	require.NotContains(t, data, "wallet_balance")
	require.Equal(t, "forbidden", data["wallet_status"])
}

// unlimited_quota 且账号没有 user_quota：仍然用 legacy 账单补账户钱包，
// Key 自身的 unlimited 标记保留。
func TestFetchBalanceUnlimitedKeyFillsWalletFromLegacyBilling(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"code":true,"data":{"object":"token_usage","total_granted":0,"total_used":0,"unlimited_quota":true}}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"billing_subscription","hard_limit_usd":3.5,"access_until":0}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"list","total_usage":25}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, true, reply.data["unlimited"], "the key stays unlimited")
	require.NotContains(t, reply.data, "remaining", "an unlimited key has no key quota")
	require.Equal(t, 3.25, reply.data["wallet_balance"])
	require.Equal(t, "available", reply.data["wallet_status"])
	require.Equal(t, 5, len(recorder.requests))
	require.NotContains(t, reply.data, "source", "without mgmt credentials the probe path is unchanged")
}

func upstreamNewAPIProbeMgmtTestAccount() *Account {
	account := upstreamNewAPIProbeTestAccount()
	account.Credentials[upstreamNewAPIMgmtTokenCredential] = "sk-mgmt-secret-1234"
	account.Credentials[upstreamNewAPIMgmtUIDCredential] = "12345"
	return account
}

// /api/user/self 的 quota 是真实余额、used_quota 是已用，按 quota_per_unit 换算。
func TestParseUpstreamNewAPIMgmtUserBalance(t *testing.T) {
	body := []byte(`{"success":true,"data":{"id":12345,"username":"test-user","quota":5000000,"used_quota":1000000}}`)
	data, err := parseUpstreamNewAPIMgmtUserBalance(body, 500000, "12345")
	require.NoError(t, err)
	require.Equal(t, true, data["is_valid"])
	require.Equal(t, "USD", data["unit"])
	require.Equal(t, false, data["unit_assumed"])
	require.Equal(t, "mgmt_api", data["source"])
	require.Equal(t, "available", data["wallet_status"])
	require.InDelta(t, 10, data["remaining"], 1e-4)
	require.InDelta(t, 2, data["quota_used"], 1e-6)
	require.InDelta(t, 2, data["used"], 1e-6)
	require.InDelta(t, 12, data["quota_limit"], 1e-6)
	require.Equal(t, "12345", data["mgmt_uid"])
	require.NotContains(t, data, "unlimited")
}

// 缺 /api/status 比例时用默认 500000，并标记 unit_assumed。
func TestParseUpstreamNewAPIMgmtUserBalanceAssumedRatio(t *testing.T) {
	body := []byte(`{"success":true,"data":{"quota":500000,"used_quota":0}}`)
	data, err := parseUpstreamNewAPIMgmtUserBalance(body, 0, "")
	require.NoError(t, err)
	require.Equal(t, true, data["unit_assumed"])
	require.Equal(t, 1.0, data["remaining"])
	require.NotContains(t, data, "mgmt_uid", "an empty uid must not be written")
}

// quota=0 是合法答复：余额正好用尽。原样换算成 0，绝不夹到负数、也绝不当成
// 解析失败（旧实现 `remaining < 0` 会把这类答复整份丢掉）。
func TestParseUpstreamNewAPIMgmtUserBalanceZeroQuota(t *testing.T) {
	body := []byte(`{"success":true,"data":{"id":12345,"quota":0,"used_quota":1000000}}`)
	data, err := parseUpstreamNewAPIMgmtUserBalance(body, 500000, "12345")
	require.NoError(t, err)
	require.InDelta(t, 0, data["remaining"], 1e-9)
	require.Equal(t, "exhausted", data["wallet_status"], "a zero balance is not an available wallet")
	require.InDelta(t, 2, data["used"], 1e-6)
	require.Equal(t, UpstreamBillingProbeStatusExhausted, upstreamBalanceDataStatus(data))
}

// quota 为负（欠费透支）同样是合法答复：原样换算成负美元，不能夹到 0——
// 夹掉之后就分不出「正好用尽」和「已经透支」，主人要看的正是这个区别。
func TestParseUpstreamNewAPIMgmtUserBalanceNegativeQuota(t *testing.T) {
	body := []byte(`{"success":true,"data":{"id":12345,"quota":-1600000,"used_quota":1000000}}`)
	data, err := parseUpstreamNewAPIMgmtUserBalance(body, 500000, "12345")
	require.NoError(t, err)
	require.InDelta(t, -3.2, data["remaining"], 1e-6)
	require.Equal(t, "exhausted", data["wallet_status"])
	require.Equal(t, UpstreamBillingProbeStatusExhausted, upstreamBalanceDataStatus(data))
}

// 哨兵/无余额且有 mgmt 字段时走管理接口：拿到真实余额，不再显示「无限额度」。
func TestFetchBalanceMgmtFallbackForUnlimitedSentinel(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"code":true,"data":{"object":"token_usage","name":"Key A","total_granted":0,"total_used":1000000,"unlimited_quota":true}}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"success":true,"data":{"id":12345,"username":"test-user","quota":5000000,"used_quota":1000000}}`),
	)
	account := upstreamNewAPIProbeMgmtTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, "mgmt_api", reply.data["source"])
	require.InDelta(t, 10, reply.data["remaining"], 1e-4)
	require.InDelta(t, 2, reply.data["used"], 1e-6)
	require.Equal(t, "12345", reply.data["mgmt_uid"])
	require.NotContains(t, reply.data, "unlimited", "a real balance replaces the unlimited marker")
	require.Equal(t, 4, len(recorder.requests))
	require.Equal(t, "https://relay.example.com/api/user/self", recorder.requests[3].URL.String())
	require.Equal(t, "Bearer sk-mgmt-secret-1234", recorder.requests[3].Header.Get("Authorization"))
	require.Equal(t, "12345", recorder.requests[3].Header.Get(upstreamNewAPIMgmtHeaderUser))
	encoded, err := json.Marshal(reply.data)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "sk-mgmt-secret-1234", "the mgmt token must never reach stored data")
}

// 没填 mgmt 字段时一次请求都不该发：升级前的行为保持不变。
func TestFetchNewAPIMgmtAccountBalanceNotConfigured(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService()
	account := upstreamNewAPIProbeTestAccount()
	data, codes, err := svc.fetchNewAPIMgmtAccountBalance(context.Background(), account, "", "https://relay.example.com/v1", 500000, time.Now())
	require.ErrorIs(t, err, errUpstreamNewAPIMgmtNotConfigured)
	require.Nil(t, data)
	require.Empty(t, codes)
	require.Empty(t, recorder.requests)
}

// 管理接口不可用时，错误串只能是稳定文本，token 必须脱敏。
func TestFetchNewAPIMgmtAccountBalanceRedactsToken(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusUnauthorized, `{"success":false,"message":"BROWSER_SESSION_REQUIRED"}`),
		upstreamNewAPIProbeTestResponse(http.StatusUnauthorized, `{"success":false,"message":"BROWSER_SESSION_REQUIRED"}`),
	)
	account := upstreamNewAPIProbeMgmtTestAccount()
	_, codes, err := svc.fetchNewAPIMgmtAccountBalance(context.Background(), account, "", "https://relay.example.com/v1", 500000, time.Now())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sk-mgmt-secret-1234")
	require.NotContains(t, codes, "sk-mgmt-secret-1234")
	require.Contains(t, codes, "self=401")
	require.Contains(t, err.Error(), "self=401")
	require.Equal(t, 2, len(recorder.requests))
	require.Equal(t, "https://relay.example.com/api/user/12345", recorder.requests[1].URL.String())
}

func TestRedactUpstreamSecret(t *testing.T) {
	require.Equal(t, "x sk-m… y", redactUpstreamSecret("x sk-mgmt y", "sk-mgmt"))
	require.Equal(t, "unchanged", redactUpstreamSecret("unchanged", "other"))
	require.Equal(t, "", redactUpstreamSecret("", "secret"))
}

// 哨兵 + 无余额：只读到 1e8 哨兵、其它信号一个都读不到，必须落 unknown 并提示
// 需要人工确认——哨兵是占位数字，不是余额，更不能凭它判「不限额」（否则会把
// 欠费账号显示成无限额度）。
func TestUpstreamBalanceDataStatusUnlimited(t *testing.T) {
	require.Equal(t, UpstreamBillingProbeStatusUnlimited, upstreamBalanceDataStatus(map[string]any{
		"unlimited": true, "used": 2, "unit": "USD",
	}))
	require.Equal(t, UpstreamBillingProbeStatusOK, upstreamBalanceDataStatus(map[string]any{
		"unlimited": true, "remaining": 10.0, "unit": "USD",
	}))
	require.Equal(t, UpstreamBillingProbeStatusOK, upstreamBalanceDataStatus(map[string]any{
		"remaining": 12.5, "unit": "USD", "wallet_status": "available",
	}))
	require.Equal(t, UpstreamBillingProbeStatusOK, upstreamBalanceDataStatus(nil))
	// 只有哨兵：unknown，且绝不停调。
	require.Equal(t, UpstreamBillingProbeStatusUnknown, upstreamBalanceDataStatus(map[string]any{
		"suspected_sentinel": true, "used": 100, "unit": "USD",
	}))
	// 余额读到 0 / 负数：exhausted，即使同时带 unlimited 标记（状态只描述读到了
	// 什么，要不要停调另算）。
	require.Equal(t, UpstreamBillingProbeStatusExhausted, upstreamBalanceDataStatus(map[string]any{
		"remaining": 0.0, "unit": "USD",
	}))
	require.Equal(t, UpstreamBillingProbeStatusExhausted, upstreamBalanceDataStatus(map[string]any{
		"remaining": -3.2, "unit": "USD",
	}))
	require.Equal(t, UpstreamBillingProbeStatusExhausted, upstreamBalanceDataStatus(map[string]any{
		"unlimited": true, "wallet_balance": -3.2, "unit": "USD",
	}))
}

// token_usage 与 status 都不可用、legacy 账单是 1e8 哨兵：只认得这是 new-api，
// 余额读不到 → unknown + 「需人工确认」，绝不能变成 unlimited。
func TestFetchBalanceLegacySentinelBecomesUnknown(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"billing_subscription","hard_limit_usd":100000000,"access_until":0}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"object":"list","total_usage":10000}`),
	)
	account := upstreamNewAPIProbeTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, true, reply.data["suspected_sentinel"])
	require.NotContains(t, reply.data, "unlimited", "a lone sentinel must never become an unlimited plan")
	require.NotContains(t, reply.data, "remaining", "the sentinel must not become a balance")
	require.NotContains(t, reply.data, "wallet_balance")
	require.InDelta(t, 100, reply.data["used"], 1e-6)
	require.Equal(t, 5, len(recorder.requests))

	snapshot := upstreamBalanceSnapshotFromResult(reply, nil, 5, time.Now())
	require.Equal(t, UpstreamBillingProbeStatusUnknown, snapshot.Status)
	// 留痕文本由探测主流程写（见 probeLoadedAccountWithIntervals），这里只锁状态。
	require.Equal(t, "", snapshot.LastError)
}

// 推理端点 403 但管理接口读到负数：两把钥匙一把被拒、一把好使，余额照样探得到。
// 状态落 exhausted，停调判定吃的就是这个负数。
func TestFetchBalanceUsageRejectedButMgmtReadsNegativeBalance(t *testing.T) {
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusForbidden, `{"success":false,"message":"no permission"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, `{"success":true,"data":{"id":12345,"username":"test-user","quota":-1600000,"used_quota":1000000}}`),
	)
	account := upstreamNewAPIProbeMgmtTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.InDelta(t, -3.2, reply.data["remaining"], 1e-6)
	require.Equal(t, "exhausted", reply.data["wallet_status"])
	require.Equal(t, 4, len(recorder.requests))
	require.Equal(t, "https://relay.example.com/api/user/self", recorder.requests[3].URL.String())

	snapshot := upstreamBalanceSnapshotFromResult(reply, nil, 5, time.Now())
	require.Equal(t, UpstreamBillingProbeStatusExhausted, snapshot.Status)

	// 负数余额必须停调：欠费透支和正好用尽是同一档。
	decision, remaining := upstreamBalanceAutoSuspendDecide(
		upstreamBalanceAutoSuspendSettings(true, nil),
		snapshot,
		upstreamBalanceAutoSuspendTestAccount(true),
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendStop, decision)
	require.InDelta(t, -3.2, remaining, 1e-6)
}

// 两把钥匙都没读出余额（推理端点 403 + 管理接口缺 scope）：站点认得、数字读不到，
// 落 unknown 并带出可执行提示，绝不停调。
func TestFetchBalanceBothKeysFailBecomesUnknown(t *testing.T) {
	scopeDenied := `{"success":false,"code":"ACCESS_TOKEN_SCOPE_DENIED","message":"scope denied","message_params":{"scope":"profile:read"}}`
	svc, recorder := upstreamNewAPIProbeTestService(
		upstreamNewAPIProbeTestResponse(http.StatusNotFound, `{"error":"not found"}`),
		upstreamNewAPIProbeTestResponse(http.StatusOK, upstreamNewAPIStatusTestBody),
		upstreamNewAPIProbeTestResponse(http.StatusForbidden, `{"success":false,"message":"no permission"}`),
		upstreamNewAPIProbeTestResponse(http.StatusForbidden, scopeDenied),
		upstreamNewAPIProbeTestResponse(http.StatusForbidden, scopeDenied),
	)
	account := upstreamNewAPIProbeMgmtTestAccount()
	reply, err := svc.fetchBalance(context.Background(), account, time.Now())
	require.NoError(t, err)
	require.Equal(t, upstreamKindNewAPI, reply.kind)
	require.Equal(t, upstreamBalanceUnknownReason, reply.failure)
	require.Equal(t, 5, len(recorder.requests))

	snapshot := upstreamBalanceSnapshotFromResult(reply, nil, 5, time.Now())
	require.Equal(t, UpstreamBillingProbeStatusUnknown, snapshot.Status)
	require.Contains(t, snapshot.LastError, upstreamNewAPIMgmtScopeDeniedCode)
	require.Contains(t, snapshot.LastError, "profile:read")

	// 读不到余额绝不停调：不确定时不动是硬性口径。
	decision, _ := upstreamBalanceAutoSuspendDecide(
		upstreamBalanceAutoSuspendSettings(true, nil),
		snapshot,
		upstreamBalanceAutoSuspendTestAccount(true),
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
}
