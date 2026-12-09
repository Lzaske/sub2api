package service

import (
	"context"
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
}
