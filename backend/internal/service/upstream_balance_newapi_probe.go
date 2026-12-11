package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

// new-api 系上游（new-api / one-api 及其二次分发）不提供 /v1/usage，余额要从
// 站点根的 /api/usage/token/ 读。这个文件只做余额读取的最小兜底：识别站点
// 类型、取站点配置的 quota_per_unit、解析 token_usage 与 legacy billing 两条
// 余额来源，把结果写进与 Sub2API 相同形状的 balance.Data，读取侧无需改动。
//
// 站点类型取值与读取侧（upstream_monitor）和前端共用：
//   - sub2api：/v1/usage 按 Sub2API usage 契约作答；
//   - newapi：/api/usage/token/ 返回 object=token_usage；
//   - openai_compatible：只有 legacy OpenAI 账单端点作答。
const (
	upstreamKindSub2API          = "sub2api"
	upstreamKindNewAPI           = "newapi"
	upstreamKindOpenAICompatible = "openai_compatible"

	// new-api 的余额端点位于站点根，且 /api/usage/token/ 要求结尾斜杠：
	// 少一个斜杠会被 301 重定向，而探测不跟随重定向。
	upstreamNewAPIUsagePath  = "/api/usage/token/"
	upstreamNewAPIStatusPath = "/api/status"

	upstreamLegacySubscriptionPath = "/v1/dashboard/billing/subscription"
	upstreamLegacyUsagePath        = "/v1/dashboard/billing/usage"

	upstreamNewAPIProbeMaxBodyBytes = 64 * 1024
	upstreamNewAPIMaxPlanNameRunes  = 64
	// upstreamNewAPIQuotaPerUnitDefault 只在 /api/status 没有报告站点比例时
	// 使用；按它换算的金额会标记 unit_assumed。
	upstreamNewAPIQuotaPerUnitDefault = 500000.0
	// upstreamLegacyUnlimitedHardLimit 是 new-api 用 legacy 账单端点表达的
	// 「不限额」标记，不是真实授权额度，不能当作余额。
	upstreamLegacyUnlimitedHardLimit = 100000000.0
)

// upstreamNewAPIUsageResponse 是 GET /api/usage/token/ 的响应。字段名沿用
// new-api 的 JSON 契约；金额单位是站点的 quota（点），需要按 quota_per_unit
// 换算成美元。
type upstreamNewAPIUsageResponse struct {
	Code *bool `json:"code"`
	Data *struct {
		Object         *string  `json:"object"`
		Name           *string  `json:"name"`
		TotalGranted   *float64 `json:"total_granted"`
		TotalUsed      *float64 `json:"total_used"`
		TotalAvailable *float64 `json:"total_available"`
		UnlimitedQuota *bool    `json:"unlimited_quota"`
		ExpiresAt      *float64 `json:"expires_at"`
		// user_quota 是账户级余额。只有 token 打开 allow_user_quota_query
		// 时才返回；关闭时该字段缺失而不是 0。
		UserQuota *struct {
			TotalAvailable *float64 `json:"total_available"`
			TotalUsed      *float64 `json:"total_used"`
		} `json:"user_quota"`
	} `json:"data"`
}

type upstreamLegacySubscriptionResponse struct {
	Object             *string  `json:"object"`
	HardLimitUSD       *float64 `json:"hard_limit_usd"`
	SoftLimitUSD       *float64 `json:"soft_limit_usd"`
	SystemHardLimitUSD *float64 `json:"system_hard_limit_usd"`
	AccessUntil        *float64 `json:"access_until"`
}

type upstreamLegacyUsageResponse struct {
	TotalUsage *float64 `json:"total_usage"`
}

// upstreamProbeHTTPReply 是一次余额端点 GET 的结果，形状与
// upstreamBalanceReply 的失败分类保持一致，便于两条路径共用调度与快照逻辑。
type upstreamProbeHTTPReply struct {
	status     int
	retryAfter time.Duration
	body       []byte
	failure    string
}

// upstreamSiteRootURL 把 path 解析到账号 base_url 的站点根，忽略 base 自带的
// 路径。账号存的是模型端点（https://host/v1、https://host/openai/v1），而
// new-api 的余额端点在站点根，buildOpenAIEndpointURL 会拼成
// /v1/api/usage/token 并丢掉结尾斜杠，因此不能用于这条路径。
func upstreamSiteRootURL(baseURL, path string) string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" {
		return strings.TrimRight(strings.TrimSpace(baseURL), "/") + path
	}
	root := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: path}
	return root.String()
}

// upstreamUnixSecondsToRFC3339 把上游的 Unix 秒时间戳格式化成 RFC3339；超出
// 合理范围的值（例如 0 表示永不过期）直接拒绝，避免渲染成公元 50000 年。
func upstreamUnixSecondsToRFC3339(seconds float64) (string, bool) {
	const maxUnixSeconds = 4102444800 // 2100-01-01T00:00:00Z
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > maxUnixSeconds {
		return "", false
	}
	return time.Unix(int64(seconds), 0).UTC().Format(time.RFC3339), true
}

// parseUpstreamNewAPIQuotaPerUnit 从 /api/status 读取站点配置的兑换比例。
// 该文档是公开元数据，但也可能被维护页或 WAF 占位，因此只接受结构正确的
// data.quota_per_unit。
func parseUpstreamNewAPIQuotaPerUnit(body []byte) (float64, bool) {
	var status struct {
		Data *struct {
			QuotaPerUnit *float64 `json:"quota_per_unit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &status); err != nil || status.Data == nil {
		return 0, false
	}
	value, ok := finiteUpstreamBalanceNumber(status.Data.QuotaPerUnit)
	if !ok || value <= 0 {
		return 0, false
	}
	return value, true
}

// parseUpstreamNewAPIUsageResponse 把 new-api 的 token_usage 响应解析成与
// Sub2API parser 相同的余额键，让账户列表与上游监控不论上游软件都读同一种
// 形状。hasUserQuota 报告响应是否携带账户级钱包：没有时调用方可以用 legacy
// 账单端点补账户余额。
//
// 金额默认使用站点 quota_per_unit；没有报告时用标记过的默认比例。
// unlimited_quota 的 Key 不能被当成空余额。
func parseUpstreamNewAPIUsageResponse(body []byte, quotaPerUnit float64) (map[string]any, bool, error) {
	var response upstreamNewAPIUsageResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, false, err
	}
	if response.Code == nil || !*response.Code || response.Data == nil ||
		response.Data.Object == nil || *response.Data.Object != "token_usage" {
		return nil, false, fmt.Errorf("unexpected new-api usage response schema")
	}
	usage := response.Data
	ratio := upstreamNewAPIQuotaPerUnitDefault
	assumed := true
	if quotaPerUnit > 0 && !math.IsNaN(quotaPerUnit) && !math.IsInf(quotaPerUnit, 0) {
		ratio, assumed = quotaPerUnit, false
	}
	amount := func(value *float64) (float64, bool) {
		number, ok := finiteUpstreamBalanceNumber(value)
		if !ok {
			return 0, false
		}
		return number / ratio, true
	}

	data := map[string]any{
		"is_valid": true, "unit": "USD", "unit_assumed": assumed, "quota_per_unit": ratio,
		// 默认按「账户钱包未授权」渲染；只有真的读到账户级余额（user_quota 或
		// legacy 账单）时才改成 available。
		"wallet_status": "forbidden",
	}
	if usage.Name != nil {
		if name := sanitizeUpstreamBalanceText(*usage.Name, upstreamNewAPIMaxPlanNameRunes); name != "" {
			data["plan_name"] = name
		}
	}
	unlimited := usage.UnlimitedQuota != nil && *usage.UnlimitedQuota
	// Key 额度与账户钱包是不同作用域。不限额的 Key 不能被编造成有限 Key
	// 额度，但有 user_quota 时仍要单独解析账户钱包。
	if unlimited {
		// 「Key 不限额」只说明这把 Key 没有额度上限，账户钱包是否不限是另一
		// 件事：wallet_status 保持 forbidden（账户余额未授权），等 user_quota
		// 或 legacy 账单真的读到账户余额再改成 available。
		data["unlimited"] = true
	}
	if used, ok := amount(usage.TotalUsed); ok {
		data["quota_used"] = used
		if unlimited {
			// 无限额度套餐没有 remaining，读取侧与前端用 used 显示「已用 $X」。
			data["used"] = used
		}
	}
	if !unlimited {
		if remaining, ok := amount(usage.TotalAvailable); ok {
			data["remaining"] = remaining
		}
		if granted, ok := amount(usage.TotalGranted); ok {
			data["quota_limit"] = granted
		}
	}
	hasUserQuota := usage.UserQuota != nil
	if hasUserQuota {
		if balance, ok := amount(usage.UserQuota.TotalAvailable); ok {
			data["wallet_balance"] = balance
			// 钱包读到了 <= 0 就不是「可用」：写成 available 会让页面在欠费时照旧
			// 显示绿色钱包，与「已因余额停调」自相矛盾。
			data["wallet_status"] = upstreamBalanceWalletStatusFor(balance)
			data["wallet_unit"] = "USD"
		}
		if used, ok := amount(usage.UserQuota.TotalUsed); ok {
			data["wallet_used"] = used
		}
	}
	// expires_at 是 Unix 秒；0 表示永不过期。
	if expiresAt, ok := finiteUpstreamBalanceNumber(usage.ExpiresAt); ok && expiresAt > 0 {
		if formatted, ok := upstreamUnixSecondsToRFC3339(expiresAt); ok {
			data["expires_at"] = formatted
		}
	}
	if _, hasRemaining := data["remaining"]; !hasRemaining && !unlimited {
		if _, hasWallet := data["wallet_balance"]; !hasWallet {
			return nil, hasUserQuota, fmt.Errorf("new-api usage response carries no balance")
		}
	}
	applyUpstreamBalanceNumericGuards(data)
	return data, hasUserQuota, nil
}

// parseUpstreamNewAPILegacyAccountBalance 把 new-api 的 legacy OpenAI 账单对
// （subscription + usage）读成账户余额，用于 /api/usage/token/ 不返回账户
// quota 的 token。new-api 为客户端兼容提供这两个端点，它们不依赖 token 的
// allow_user_quota_query 开关。
//
// 1e8 标记是 new-api 的「不限额」占位，既不是授权额度，也不能据此算余额。
func parseUpstreamNewAPILegacyAccountBalance(subscriptionBody, usageBody []byte) (map[string]any, error) {
	var subscription upstreamLegacySubscriptionResponse
	if err := json.Unmarshal(subscriptionBody, &subscription); err != nil {
		return nil, err
	}
	if upstreamLegacyBillingIsNewAPISentinel(subscriptionBody) {
		return nil, fmt.Errorf("new-api billing sentinel is not an account balance")
	}
	hardLimit, ok := finiteUpstreamBalanceNumber(subscription.HardLimitUSD)
	if !ok || hardLimit <= 0 {
		return nil, fmt.Errorf("unexpected billing subscription response schema")
	}
	// legacy 账单直接以美元计价，不涉及 quota_per_unit 换算，因此不标
	// unit_assumed。
	data := map[string]any{
		"is_valid":    true,
		"unit":        "USD",
		"quota_limit": hardLimit,
	}
	used := 0.0
	if len(usageBody) > 0 {
		var usage upstreamLegacyUsageResponse
		if err := json.Unmarshal(usageBody, &usage); err == nil {
			// total_usage 以美分计。
			if cents, ok := finiteUpstreamBalanceNumber(usage.TotalUsage); ok && cents >= 0 {
				used = cents / 100
			}
		}
	}
	data["quota_used"] = used
	// 透支原样保留：used 超过 hard_limit 时 remaining 是负数，那正是「欠费」的
	// 真实读数。clamp 到 0 会把「欠了 $3.20」显示成「剩 $0」，停调理由也就没了。
	data["remaining"] = hardLimit - used
	if accessUntil, ok := finiteUpstreamBalanceNumber(subscription.AccessUntil); ok && accessUntil > 0 {
		if formatted, ok := upstreamUnixSecondsToRFC3339(accessUntil); ok {
			data["expires_at"] = formatted
		}
	}
	applyUpstreamBalanceNumericGuards(data)
	return data, nil
}

// upstreamLegacySubscriptionUsable 报告 legacy subscription 是不是一份真正的
// 账单应答：结构正确，且不是 new-api 的不限额占位。调用方据此决定要不要再
// 多问一次 usage，避免对维护页或错误信封白打一次上游。
func upstreamLegacySubscriptionUsable(body []byte) bool {
	var subscription upstreamLegacySubscriptionResponse
	if err := json.Unmarshal(body, &subscription); err != nil {
		return false
	}
	if upstreamLegacyBillingIsNewAPISentinel(body) {
		return false
	}
	hardLimit, ok := finiteUpstreamBalanceNumber(subscription.HardLimitUSD)
	return ok && hardLimit > 0
}

// upstreamProbeEndpointRejected 报告上游是否明确拒绝了这个 Key 或要求退避。
// 这两种答复都要立刻停止后续端点：继续换端点只会加深封禁，或者无视上游刚
// 要求的退避时间。
func upstreamProbeEndpointRejected(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

// upstreamLegacyBillingIsNewAPISentinel 报告 legacy subscription 是否带 new-api
// 的不限额标记（hard/soft/system limit = 1e8）。真实 OpenAI 账单不会返回这个
// 数字，所以它本身就是一个指纹：站点 /api/status 404 时也能据此识别 new-api。
func upstreamLegacyBillingIsNewAPISentinel(body []byte) bool {
	var subscription upstreamLegacySubscriptionResponse
	if err := json.Unmarshal(body, &subscription); err != nil {
		return false
	}
	for _, value := range []*float64{
		subscription.HardLimitUSD,
		subscription.SoftLimitUSD,
		subscription.SystemHardLimitUSD,
	} {
		if limit, ok := finiteUpstreamBalanceNumber(value); ok && limit >= upstreamLegacyUnlimitedHardLimit {
			return true
		}
	}
	return false
}

// mergeUpstreamNewAPILegacyAccountBalance 把 legacy 账单读到的账户级余额补进
// token_usage 的解析结果。token 本身仍保留 Key 额度（remaining），账户钱包
// 单独落 wallet_balance，读取侧会优先展示 Key 额度并在下方并列账户钱包。
func mergeUpstreamNewAPILegacyAccountBalance(data, legacy map[string]any) {
	if data == nil || legacy == nil {
		return
	}
	if balance, ok := legacy["remaining"].(float64); ok {
		data["wallet_balance"] = balance
		data["wallet_unit"] = "USD"
		// legacy 账单同样可能透支：<= 0 的钱包不能写成 available。
		data["wallet_status"] = upstreamBalanceWalletStatusFor(balance)
	}
	if used, ok := legacy["quota_used"].(float64); ok {
		data["wallet_used"] = used
		// 无限额度行没有 wallet_balance，读取侧展示的已用金额来自 top-level 的
		// used/quota_used；token_usage 没给出时可用 legacy usage 补上。
		if unlimited, _ := data["unlimited"].(bool); unlimited {
			if _, has := data["used"]; !has {
				data["used"] = used
			}
			if _, has := data["quota_used"]; !has {
				data["quota_used"] = used
			}
		}
	}
	if _, has := data["expires_at"]; !has {
		if expires, ok := legacy["expires_at"].(string); ok && expires != "" {
			data["expires_at"] = expires
		}
	}
	applyUpstreamBalanceNumericGuards(data)
}

// fetchUpstreamProbeEndpoint 是余额兜底路径的 GET：与 /v1/usage 探测共用同一
// 套传输画像、代理、TLS 画像与超时；authenticated=false 时不带 Key、不套账号
// 的自定义请求头（/api/status 是公开元数据）。
func (s *UpstreamBillingProbeService) fetchUpstreamProbeEndpoint(
	ctx context.Context,
	account *Account,
	proxyURL, requestURL string,
	maxBodyBytes int,
	authenticated bool,
	now time.Time,
) upstreamProbeHTTPReply {
	var result upstreamProbeHTTPReply
	if s == nil || s.accountTestService == nil || s.accountTestService.httpUpstream == nil {
		result.failure = "transport_unavailable"
		return result
	}
	probeCtx, cancel := context.WithTimeout(ctx, upstreamBillingProbeRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, requestURL, nil)
	if err != nil {
		result.failure = "request_build_failed"
		return result
	}
	profile := HTTPUpstreamProfileDefault
	if account.Platform == PlatformOpenAI {
		profile = HTTPUpstreamProfileOpenAI
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), profile))
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(req.Context()))
	req.Header.Set("Accept", "application/json")
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+account.GetCredential("api_key"))
		account.ApplyHeaderOverrides(req.Context(), req.Header)
	}
	// /api/status 是公开元数据：不带账号 Key，也不套账号的自定义请求头。
	// 这里不使用 PublicHostsOnly：自建 new-api 常常部署在内网/私网地址，
	// 强制公网解析会让它的 /api/status 永远取不到。
	var tlsProfile *tlsfingerprint.Profile
	if s.accountTestService.tlsFPProfileService != nil {
		tlsProfile = s.accountTestService.tlsFPProfileService.ResolveTLSProfile(account)
	}
	resp, err := s.accountTestService.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		result.failure = "request_failed"
		return result
	}
	if resp == nil || resp.Body == nil {
		result.failure = "empty_response"
		return result
	}
	defer func() { _ = resp.Body.Close() }()
	result.status = resp.StatusCode
	result.retryAfter = retryAfter(resp.Header, now)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(maxBodyBytes)+1))
	if readErr != nil {
		result.failure = "response_read_failed"
		return result
	}
	if len(body) > maxBodyBytes {
		result.failure = "response_too_large"
		return result
	}
	result.body = body
	return result
}

// fallbackBalanceNewAPI 在 /v1/usage 404/405 或响应不符合 Sub2API schema 时
// 读取 new-api 系上游的余额。它最多按顺序请求：/api/status（取兑换比例，公开）、
// /api/usage/token/（Key 额度与账户钱包）、legacy subscription + usage（账户
// 级余额兜底）。
//
// 任何一步失败都不会抹掉已经读到的数据；全部失败时原样返回 /v1/usage 的
// 结果，交给原有分类逻辑记为 unsupported / invalid_response。
func (s *UpstreamBillingProbeService) fallbackBalanceNewAPI(
	ctx context.Context,
	account *Account,
	baseURL, proxyURL string,
	now time.Time,
	primary upstreamBalanceReply,
) (upstreamBalanceReply, error) {
	quotaPerUnit := 0.0
	statusReply := s.fetchUpstreamProbeEndpoint(ctx, account, proxyURL,
		upstreamSiteRootURL(baseURL, upstreamNewAPIStatusPath), upstreamNewAPIProbeMaxBodyBytes, false, now)
	if upstreamProbeEndpointRejected(statusReply.status) {
		return primary, nil
	}
	if statusReply.failure == "" && statusReply.status >= 200 && statusReply.status < 300 {
		quotaPerUnit, _ = parseUpstreamNewAPIQuotaPerUnit(statusReply.body)
	}

	usageReply := s.fetchUpstreamProbeEndpoint(ctx, account, proxyURL,
		upstreamSiteRootURL(baseURL, upstreamNewAPIUsagePath), upstreamNewAPIProbeMaxBodyBytes, true, now)
	if upstreamProbeEndpointRejected(usageReply.status) {
		// 推理 Key 被拒或要求退避：不再拿同一把 Key 打 legacy 账单。
		//
		// 但账户管理接口用的是另一把钥匙（newapi_mgmt_token）：它与推理 Key 的
		// 失效是两回事，账号可能只是欠费、Key 本身好好的。因此这里仍然试一次
		// 管理接口读 quota——只试一次，失败就原样退回，不换端点、不重试，
		// 避免在退避窗口里打出重试风暴。
		mgmt, _, mgmtErr := s.fetchNewAPIMgmtAccountBalance(ctx, account, proxyURL, baseURL, quotaPerUnit, now)
		if mgmtErr == nil {
			return upstreamBalanceReply{
				status: http.StatusOK,
				kind:   upstreamKindNewAPI,
				data:   mgmt,
			}, nil
		}
		// 两把钥匙都没读出余额。推理 Key 被拒（401/403）说明站点确实有这个端点，
		// 只是我们的钥匙不够用：这是「认得站点、读不到数字」，落 unknown 而不是
		// unsupported（后者会让人以为站点压根不支持余额读取）。
		// 429 是退避而不是鉴权问题，保持原来的 unsupported 口径。
		if usageReply.status == http.StatusUnauthorized || usageReply.status == http.StatusForbidden {
			return upstreamBalanceReply{
				status:  usageReply.status,
				kind:    upstreamKindNewAPI,
				failure: upstreamBalanceUnknownReason,
				note:    upstreamBalanceUnknownNote(mgmtErr, usageReply.status),
			}, nil
		}
		return primary, nil
	}
	if usageReply.failure == "" && usageReply.status >= 200 && usageReply.status < 300 {
		if data, _, err := parseUpstreamNewAPIUsageResponse(usageReply.body, quotaPerUnit); err == nil {
			// 读不到任何有限金额时（典型是无限额度套餐：只有 unlimited 标记与
			// 已用金额），依次尝试账户管理 API（真实账户余额）→ legacy 账户
			// 钱包。填了管理凭据的站点因此能显示真实余额，而不是「无限额度」。
			if !upstreamBalanceDataHasFiniteMoney(data) {
				if mgmt, _, mgmtErr := s.fetchNewAPIMgmtAccountBalance(ctx, account, proxyURL, baseURL, quotaPerUnit, now); mgmtErr == nil {
					data = mgmt
				} else if _, hasWallet := data["wallet_balance"]; !hasWallet {
					if legacy, _, err := s.fetchNewAPILegacyAccountBalance(ctx, account, proxyURL, baseURL, now); err == nil {
						mergeUpstreamNewAPILegacyAccountBalance(data, legacy)
					}
				}
			} else if _, hasWallet := data["wallet_balance"]; !hasWallet {
				// 没读到账户钱包时（user_quota 缺失，或 user_quota 里没有可解析的
				// 余额）用 legacy 账单补一次：它不受 allow_user_quota_query 影响，
				// 且不会覆盖 Key 自身的 remaining。
				if legacy, _, err := s.fetchNewAPILegacyAccountBalance(ctx, account, proxyURL, baseURL, now); err == nil {
					mergeUpstreamNewAPILegacyAccountBalance(data, legacy)
				}
			}
			return upstreamBalanceReply{
				status:     usageReply.status,
				retryAfter: usageReply.retryAfter,
				kind:       upstreamKindNewAPI,
				data:       data,
			}, nil
		}
	}
	// token_usage 不能给出余额（旧 one-api 没有该端点，或站点关闭 token 统计）：
	// 先试账户管理 API（有凭据时），再用 legacy 账单的账号级余额兜底。后者是
	// OpenAI 兼容账单契约，因此把 kind 记为 openai_compatible，不冒充 newapi。
	mgmt, _, mgmtErr := s.fetchNewAPIMgmtAccountBalance(ctx, account, proxyURL, baseURL, quotaPerUnit, now)
	if mgmtErr == nil {
		return upstreamBalanceReply{
			status: http.StatusOK,
			kind:   upstreamKindNewAPI,
			data:   mgmt,
		}, nil
	}
	// 管理接口认得我们、只是令牌没权限：站点支持余额读取，我们只是读不到数字。
	// 落 unknown 并带上可执行提示（缺哪个 scope / 填成了 API Key），绝不停调。
	if hint := upstreamNewAPIMgmtAuthHintFromError(mgmtErr); hint != "" {
		return upstreamBalanceReply{
			status:  http.StatusOK,
			kind:    upstreamKindNewAPI,
			failure: upstreamBalanceUnknownReason,
			note:    hint,
		}, nil
	}
	if legacy, sentinel, err := s.fetchNewAPILegacyAccountBalance(ctx, account, proxyURL, baseURL, now); err == nil {
		kind := upstreamKindOpenAICompatible
		if sentinel {
			// 哨兵是 new-api 的指纹：它证明站点是 new-api 的无限额度套餐。
			kind = upstreamKindNewAPI
		}
		return upstreamBalanceReply{
			status: http.StatusOK,
			kind:   kind,
			data:   legacy,
		}, nil
	}
	return primary, nil
}

// fetchNewAPILegacyAccountBalance 读取 legacy subscription 与 usage 对。第二个
// 返回值报告这份账单是不是 new-api 的 1e8 哨兵：哨兵不是余额，但也不能当成
// 探测失败——它证明站点是 new-api，因此返回一份只带已用金额、标记
// suspected_sentinel 的数据，让状态落 unknown（需要人工确认），而不是
// unsupported，更不是 unlimited。
func (s *UpstreamBillingProbeService) fetchNewAPILegacyAccountBalance(
	ctx context.Context,
	account *Account,
	proxyURL, baseURL string,
	now time.Time,
) (map[string]any, bool, error) {
	subscriptionReply := s.fetchUpstreamProbeEndpoint(ctx, account, proxyURL,
		buildOpenAIEndpointURL(baseURL, upstreamLegacySubscriptionPath), upstreamNewAPIProbeMaxBodyBytes, true, now)
	if subscriptionReply.failure != "" || subscriptionReply.status < 200 || subscriptionReply.status >= 300 || len(subscriptionReply.body) == 0 {
		return nil, false, fmt.Errorf("legacy billing subscription unavailable")
	}
	sentinel := upstreamLegacyBillingIsNewAPISentinel(subscriptionReply.body)
	var usageBody []byte
	// 哨兵也要读 usage：它能给出已用金额，这是哨兵行唯一可展示的数字。
	if sentinel || upstreamLegacySubscriptionUsable(subscriptionReply.body) {
		usageReply := s.fetchUpstreamProbeEndpoint(ctx, account, proxyURL,
			buildOpenAIEndpointURL(baseURL, upstreamLegacyUsagePath), upstreamNewAPIProbeMaxBodyBytes, true, now)
		if usageReply.failure == "" && usageReply.status >= 200 && usageReply.status < 300 {
			usageBody = usageReply.body
		}
	}
	if sentinel {
		return upstreamNewAPILegacySentinelBalance(usageBody), true, nil
	}
	data, err := parseUpstreamNewAPILegacyAccountBalance(subscriptionReply.body, usageBody)
	return data, false, err
}

// upstreamBalanceUnknownNote 组装「站点认得、余额读不到」时的可执行提示。
//
// 优先用管理接口的鉴权提示（缺哪个 scope / 填成了 API Key / 该去哪里勾）——
// 那是主人真正要动手的地方；没有管理接口提示时退一步说明「推理 Key 被拒」，
// 免得只留一个没头没尾的 unknown。
func upstreamBalanceUnknownNote(mgmtErr error, usageStatus int) string {
	if hint := upstreamNewAPIMgmtAuthHintFromError(mgmtErr); hint != "" {
		return hint
	}
	if errors.Is(mgmtErr, errUpstreamNewAPIMgmtNotConfigured) {
		return fmt.Sprintf(
			"inference key rejected (%d); no management token configured, so the account balance cannot be read",
			usageStatus,
		)
	}
	return fmt.Sprintf(
		"inference key rejected (%d) and the management api is unavailable; the account balance could not be read",
		usageStatus,
	)
}

// upstreamNewAPILegacySentinelBalance 把 legacy 账单读到的 1e8 哨兵原样记下来，
// 不编造 remaining / wallet_balance（哨兵的数字不是余额）。
//
// 哨兵本身不能判「不限额」：它是 new-api 的占位数字，不是额度。判 unlimited 至少
// 还要一个显式信号（/api/usage/token/ 的 unlimited_quota=true，或管理接口确认），
// 而这条路径上那些信号都已经读不到了。因此只标 suspected_sentinel，让状态落
// unknown：读不到可信余额，绝不停调，页面提示需要人工确认。
func upstreamNewAPILegacySentinelBalance(usageBody []byte) map[string]any {
	data := map[string]any{
		"is_valid":           true,
		"unit":               "USD",
		"suspected_sentinel": true,
		// 账户钱包未授权：哨兵没有给出任何账户余额，不能写成 available。
		"wallet_status": "forbidden",
	}
	if len(usageBody) > 0 {
		var usage upstreamLegacyUsageResponse
		if err := json.Unmarshal(usageBody, &usage); err == nil {
			if cents, ok := finiteUpstreamBalanceNumber(usage.TotalUsage); ok && cents >= 0 {
				used := cents / 100
				data["used"] = used
				data["quota_used"] = used
			}
		}
	}
	applyUpstreamBalanceNumericGuards(data)
	return data
}
