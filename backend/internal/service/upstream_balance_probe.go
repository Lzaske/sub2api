package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

const (
	// upstreamBalanceProbePath 是 key 级 usage 端点（CC Switch usage 契约），
	// 所有 Sub2API 上游都提供。它用账号已保存的 API key 鉴权；面板的
	// /api/v1/user/profile 需要上游登录会话，账号并不持有。
	upstreamBalanceProbePath = "/v1/usage"
	// /v1/usage 在余额旁边还会返回按模型与按天的统计，因此允许比 billing
	// 端点更大的响应体。
	upstreamBalanceProbeMaxBodyBytes     = 256 * 1024
	upstreamBalanceProbeMaxWindows       = 8
	upstreamBalanceProbeMaxPlanNameRunes = 64
	upstreamBalanceProbeMaxTokenLength   = 32
	// upstreamBalanceProbeMaxNumeric 是余额数值的安全上限。上游监控的
	// upstream_monitor_state.last_balance 与 upstream_balance_samples.balance
	// 都是 NUMERIC(20,8)：绝对值达到 1e11 时不再写数值，只保留文本，避免
	// 采样或汇总阶段把整条 INSERT 打回。
	upstreamBalanceProbeMaxNumeric = 1e11
)

var (
	errBalanceUnsupported        = errors.New("unsupported")
	errUpstreamBalanceInvalidKey = errors.New("invalid_key")
)

// UpstreamBalanceSnapshot 是从 GET /v1/usage 读到的上游余额。它嵌在
// UpstreamBillingProbeSnapshot 里，因此凡是丢弃探测快照的路径（Key、
// BaseURL 或代理变化）都会连同余额一起丢弃。状态沿用探测状态值，但与
// 倍率状态分开记录，因为两个端点可以各自缺失。
type UpstreamBalanceSnapshot struct {
	Status        string         `json:"status"`
	Data          map[string]any `json:"data,omitempty"`
	ReceivedAt    *time.Time     `json:"received_at,omitempty"`
	FreshUntil    *time.Time     `json:"fresh_until,omitempty"`
	LastAttemptAt time.Time      `json:"last_attempt_at"`
	NextProbeAt   *time.Time     `json:"next_probe_at,omitempty"`
	HTTPStatus    int            `json:"http_status,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
}

// upstreamBalanceSnapshotNotDueYet 报告余额是否还没到下一次探测时间。
// NextProbeAt 缺失或为零值时视为已到期，旧快照因此会在升级后的第一轮
// 立即补一次余额读取。
func upstreamBalanceSnapshotNotDueYet(balance *UpstreamBalanceSnapshot, now time.Time) bool {
	if balance == nil || balance.NextProbeAt == nil || balance.NextProbeAt.IsZero() {
		return false
	}
	return now.Before(*balance.NextProbeAt)
}

type upstreamUsageBalanceResponse struct {
	Mode         *string                           `json:"mode"`
	IsValid      *bool                             `json:"isValid"`
	Status       *string                           `json:"status"`
	PlanName     *string                           `json:"planName"`
	Remaining    *float64                          `json:"remaining"`
	Unit         *string                           `json:"unit"`
	Balance      *float64                          `json:"balance"`
	Quota        *upstreamUsageBalanceQuota        `json:"quota"`
	Subscription *upstreamUsageBalanceSubscription `json:"subscription"`
	RateLimits   []upstreamUsageBalanceRateLimit   `json:"rate_limits"`
	ExpiresAt    *string                           `json:"expires_at"`
}

type upstreamUsageBalanceQuota struct {
	Limit     *float64 `json:"limit"`
	Used      *float64 `json:"used"`
	Remaining *float64 `json:"remaining"`
}

type upstreamUsageBalanceSubscription struct {
	DailyUsageUSD   *float64 `json:"daily_usage_usd"`
	WeeklyUsageUSD  *float64 `json:"weekly_usage_usd"`
	MonthlyUsageUSD *float64 `json:"monthly_usage_usd"`
	DailyLimitUSD   *float64 `json:"daily_limit_usd"`
	WeeklyLimitUSD  *float64 `json:"weekly_limit_usd"`
	MonthlyLimitUSD *float64 `json:"monthly_limit_usd"`
	ExpiresAt       *string  `json:"expires_at"`
}

type upstreamUsageBalanceRateLimit struct {
	Window  *string  `json:"window"`
	Limit   *float64 `json:"limit"`
	Used    *float64 `json:"used"`
	ResetAt *string  `json:"reset_at"`
}

// upstreamBalanceReply 是一次 /v1/usage 请求的结果。failure 记录传输层或
// 前置校验的失败原因，非 2xx 状态由 upstreamBalanceSnapshotFromResult 按
// 状态码归类。
//
// kind 与 data 只由 new-api 兜底路径填写：kind 是识别出的站点类型
// （sub2api / newapi / openai_compatible），data 是已经解析好的余额键。
// 两者都为空时，快照仍按原逻辑解析 body，既有路径行为不变。
type upstreamBalanceReply struct {
	body       []byte
	status     int
	failure    string
	retryAfter time.Duration
	kind       string
	data       map[string]any
	// note 是一句可执行的排障提示（典型是管理接口鉴权失败：缺哪个 scope、该去哪里
	// 勾）。它只进余额快照的 last_error，绝不进日志或接口返回值。
	note string
}

// upstreamBalanceUnknownReason 表示「上游认得、但一个可信余额都没读到」。它与
// unsupported（上游压根没有这个端点）和 failed（请求失败）都不同：账号可能只是
// 管理令牌缺权限，主人补上 scope 就能读到真实余额。
const upstreamBalanceUnknownReason = "unknown"

// upstreamBalanceProbeFollowRate 报告倍率请求之后是否还应该请求余额：
// 传输失败会重复，401/403/429 表示上游拒绝 Key 或要求退避，再打一次只会
// 加重限流与 IP 封禁。
func upstreamBalanceProbeFollowRate(statusCode int) bool {
	switch statusCode {
	case 0, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return false
	}
	return true
}

// upstreamBalanceFailureDelay 为余额段的失败选择下一次重探间隔。401/403 表示
// 上游拒绝了这个 Key 或这个 IP，只有换 Key 或解封后才可能恢复：没有理由每轮
// 都拿同一个 Key 打被拒的端点，所以借用 unsupported 的加长退避把周期拉长。
// 其余失败沿用普通指数退避，429 的 Retry-After 仍然优先。
func upstreamBalanceFailureDelay(statusCode, intervalMinutes int, retryAfterDuration time.Duration) time.Duration {
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return unsupportedProbeDelay(intervalMinutes, retryAfterDuration)
	}
	return nextProbeDelay(intervalMinutes, retryAfterDuration)
}

// upstreamBalanceProbeURL 拼出裸 /v1/usage 端点。实测该端点不带
// days/start_date/end_date 也返回 200 且余额齐全，这些参数只影响
// daily_usage 的窗口长度；为了不额外压垮上游的按天聚合，这里一律裸 GET。
func upstreamBalanceProbeURL(baseURL string) string {
	return buildOpenAIEndpointURL(baseURL, upstreamBalanceProbePath)
}

// fetchBalance 读取一次 /v1/usage。它只做余额读取与响应搬运；任何失败都
// 写回 reply.failure，使调用方能把余额失败与倍率结果分开处理。
func (s *UpstreamBillingProbeService) fetchBalance(ctx context.Context, account *Account, now time.Time) (upstreamBalanceReply, error) {
	var result upstreamBalanceReply
	fail := func(reason string) (upstreamBalanceReply, error) {
		result.failure = reason
		return result, errors.New(reason)
	}
	if s == nil || s.accountTestService == nil || s.accountTestService.httpUpstream == nil {
		return fail("transport_unavailable")
	}
	// 平台放宽后取数直读 credentials：所有 API-key 平台的密钥与自定义上游
	// 统一存放在 credentials.api_key / credentials.base_url。
	apiKey := account.GetCredential("api_key")
	if apiKey == "" {
		return fail("missing_api_key")
	}
	baseURL := account.GetCredential("base_url")
	if account.RoutesProtocolByInbound() && account.IsAdaptiveAPIProtocol() {
		baseURL = account.GetCNProtocolBaseURL(APIProtocolChatCompletions)
	}
	// 官方 API 根域不提供 /v1/usage。空 base_url 同样视为官方域：OpenAI
	// 账号会由 fetchBilling 补成 api.openai.com，但余额不能跟着把 Key
	// 发到第二个官方路径。
	if upstreamBillingProbeTargetIsOfficialAPI(baseURL) {
		result.failure = "unsupported"
		return result, errBalanceUnsupported
	}
	normalizedBaseURL, err := s.accountTestService.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return fail("invalid_base_url")
	}
	proxyURL := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return fail("proxy_unavailable")
		}
		if account.Proxy.ID != *account.ProxyID {
			return result, ErrUpstreamBillingProbeIdentityChanged
		}
		proxyURL = account.Proxy.URL()
	}
	probeURL := upstreamBalanceProbeURL(normalizedBaseURL)
	probeCtx, cancel := context.WithTimeout(ctx, upstreamBillingProbeRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return fail("request_build_failed")
	}
	// OpenAI 账号保持官方 openai 传输画像；其他平台探测走默认画像。
	profile := HTTPUpstreamProfileDefault
	if account.Platform == PlatformOpenAI {
		profile = HTTPUpstreamProfileOpenAI
	}
	reqCtx := WithHTTPUpstreamProfile(req.Context(), profile)
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(reqCtx))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	var tlsProfile *tlsfingerprint.Profile
	if s.accountTestService.tlsFPProfileService != nil {
		tlsProfile = s.accountTestService.tlsFPProfileService.ResolveTLSProfile(account)
	}
	resp, err := s.accountTestService.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		return fail("request_failed")
	}
	if resp == nil || resp.Body == nil {
		return fail("empty_response")
	}
	defer func() { _ = resp.Body.Close() }()
	result.status = resp.StatusCode
	result.retryAfter = retryAfter(resp.Header, now)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, upstreamBalanceProbeMaxBodyBytes+1))
	if readErr != nil {
		return fail("response_read_failed")
	}
	if len(body) > upstreamBalanceProbeMaxBodyBytes {
		return fail("response_too_large")
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		result.failure = "unsupported"
		// new-api 系上游没有 /v1/usage；交给兜底路径读取它自己的余额端点。
		// 兜底全部不可用时仍按 unsupported 处理，保持升级前的行为。
		if fallback, fallbackErr := s.fallbackBalanceNewAPI(ctx, account, normalizedBaseURL, proxyURL, now, result); fallbackErr == nil && fallback.kind != "" {
			return fallback, nil
		}
		return result, errBalanceUnsupported
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 非 2xx 由 snapshotFromResult 按状态码归类，不在这里写死原因。
		return result, nil
	}
	result.body = body
	// 200 不等于契约成立：new-api 错误信封、维护页或其它 JSON 也会是 2xx。
	// 只有在 body 不是 Sub2API usage 契约时才尝试 new-api 兜底；上游明确判
	// Key 无效（isValid=false）时不再换端点。
	if _, parseErr := parseUpstreamBalanceResponse(body); parseErr != nil && !errors.Is(parseErr, errUpstreamBalanceInvalidKey) {
		if fallback, fallbackErr := s.fallbackBalanceNewAPI(ctx, account, normalizedBaseURL, proxyURL, now, result); fallbackErr == nil && fallback.kind != "" {
			return fallback, nil
		}
	}
	result.kind = upstreamKindSub2API
	return result, nil
}

// upstreamBalanceSnapshotFromResult 把一次 /v1/usage 响应变成要落库的余额。
// 失败时保留上一次成功的数据与原始时间戳，与倍率快照一致，读者仍能判断
// 它何时过期。
func upstreamBalanceSnapshotFromResult(
	result upstreamBalanceReply,
	previous *UpstreamBalanceSnapshot,
	intervalMinutes int,
	now time.Time,
) *UpstreamBalanceSnapshot {
	reason := result.failure
	if reason == "" {
		switch {
		case result.status == http.StatusNotFound || result.status == http.StatusMethodNotAllowed:
			reason = "unsupported"
		case result.status < 200 || result.status >= 300:
			reason = upstreamBalanceFailureReason(result.status)
		default:
			data := result.data
			var err error
			if data == nil {
				data, err = parseUpstreamBalanceResponse(result.body)
			}
			if err == nil {
				return &UpstreamBalanceSnapshot{
					Status:        upstreamBalanceDataStatus(data),
					Data:          data,
					ReceivedAt:    probeTimePtr(now),
					FreshUntil:    probeTimePtr(now.Add(2 * time.Duration(intervalMinutes) * time.Minute)),
					LastAttemptAt: now,
					HTTPStatus:    result.status,
				}
			}
			// isValid=false 表示上游明确拒绝了这个 Key；它与响应体畸形是两回事，
			// 页面排障需要区分。
			if errors.Is(err, errUpstreamBalanceInvalidKey) {
				reason = "invalid_key"
			} else {
				reason = "invalid_response"
			}
		}
	}
	status := UpstreamBillingProbeStatusFailed
	switch reason {
	case "unsupported":
		status = UpstreamBillingProbeStatusUnsupported
	case upstreamBalanceUnknownReason:
		// 上游认得、但一个可信余额都没读到（典型是管理令牌缺 scope）。它既不是
		// unsupported（上游有这个端点），也不是 failed（请求本身没坏）：账号可能
		// 只是缺权限，主人补上 scope 就能读到真实余额。绝不停调。
		status = UpstreamBillingProbeStatusUnknown
	}
	snapshot := &UpstreamBalanceSnapshot{
		Status:        status,
		LastAttemptAt: now,
		HTTPStatus:    result.status,
		LastError:     reason,
	}
	if result.note != "" {
		// 可执行提示排在稳定原因之后：先说「是什么状态」，再说「怎么修」。
		if snapshot.LastError == "" {
			snapshot.LastError = result.note
		} else {
			snapshot.LastError = snapshot.LastError + "; " + result.note
		}
	}
	if previous != nil {
		snapshot.Data = previous.Data
		snapshot.ReceivedAt = previous.ReceivedAt
		snapshot.FreshUntil = previous.FreshUntil
	}
	return snapshot
}

// upstreamBalanceDataStatus 决定一次解析成功的余额快照对外显示什么状态。
//
// 读到有限金额（Key 剩余额度或账户钱包余额）时：金额 > 0 是 ok，金额 <= 0 是
// exhausted——上游好好地回答了「你还剩多少钱」，只是答案是「没了」或「负数」，
// 这既不是 ok 也不是 unsupported。
//
// 注意状态只描述「读到了什么」，不描述「要不要停调」：即使数据带显式 unlimited
// 标记，金额 <= 0 仍然落 exhausted，页面才能如实显示「钱包是负的」。要不要因此
// 停调由 upstreamBalanceAutoSuspendDecide 判定，那里对 unlimited 一律不停。
//
// 只有「不限额」标记、却没有任何可以显示的金额时才是 unlimited：new-api 的
// 无限额度套餐就是这种形态——/api/usage/token/ 明确回 unlimited_quota=true
// （显式信号），dashboard 账单给的是 1e8 哨兵（不是余额），但能报出已用金额。
//
// suspected_sentinel 表示只读到 1e8 哨兵、其它信号一个都读不到。它落 unknown：
// 哨兵不是余额，猜错就会把还有钱的账号停掉，所以绝不能凭它判 unlimited。
func upstreamBalanceDataStatus(data map[string]any) string {
	if data == nil {
		return UpstreamBillingProbeStatusOK
	}
	if remaining, hasRemaining := data["remaining"].(float64); hasRemaining {
		if remaining <= 0 {
			return UpstreamBillingProbeStatusExhausted
		}
		return UpstreamBillingProbeStatusOK
	}
	if wallet, hasWallet := data["wallet_balance"].(float64); hasWallet {
		if wallet <= 0 {
			return UpstreamBillingProbeStatusExhausted
		}
		return UpstreamBillingProbeStatusOK
	}
	if suspected, _ := data["suspected_sentinel"].(bool); suspected {
		return UpstreamBillingProbeStatusUnknown
	}
	if upstreamBalanceDataIsUnlimited(data) {
		return UpstreamBillingProbeStatusUnlimited
	}
	return UpstreamBillingProbeStatusOK
}

// upstreamBalanceWalletStatusFor 给读到的账户钱包余额定 wallet_status：<= 0 不是
// 「可用」。写成 available 会让页面在欠费时照旧显示绿色钱包，与「已因余额停调」
// 自相矛盾。
func upstreamBalanceWalletStatusFor(balance float64) string {
	if balance <= 0 {
		return "exhausted"
	}
	return "available"
}

// upstreamBalanceDataIsUnlimited 报告这份数据是否带显式的「不限额」信号。
// 只有显式信号才算：1e8 哨兵这类占位数字永远不算余额，也永远不算不限额。
func upstreamBalanceDataIsUnlimited(data map[string]any) bool {
	if data == nil {
		return false
	}
	unlimited, _ := data["unlimited"].(bool)
	return unlimited
}

// upstreamBalanceExplicitRemaining 取出这份余额数据里「可以拿来判停调」的明确
// 剩余金额。口径按优先级：
//  1. remaining（Key 剩余额度 / 账户余额，取决于来源）；
//  2. wallet_balance（账户钱包余额）。
//
// 返回 false 表示一个可信的金额都没有（典型是只读到哨兵或只有已用金额），
// 调用方必须因此不做任何停调或恢复动作：读不到就不动，fail-safe 是不停调。
//
// 绝对值达到 1e11 的值已经被 applyUpstreamBalanceNumericGuards 降级成文本，
// 不会以 float64 出现在这里，因此不会被当成余额。
func upstreamBalanceExplicitRemaining(data map[string]any) (float64, bool) {
	if data == nil {
		return 0, false
	}
	if value, ok := data["remaining"].(float64); ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
		return value, true
	}
	if value, ok := data["wallet_balance"].(float64); ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
		return value, true
	}
	return 0, false
}

// upstreamBalanceDataHasFiniteMoney 报告解析结果里有没有可显示、可累加的有限
// 金额。没有时调用方才知道该去读账户管理接口或 legacy 账户钱包。
func upstreamBalanceDataHasFiniteMoney(data map[string]any) bool {
	if data == nil {
		return false
	}
	if _, ok := data["remaining"].(float64); ok {
		return true
	}
	if _, ok := data["wallet_balance"].(float64); ok {
		return true
	}
	return false
}

// upstreamBalanceFailureReason 把余额端点的拒绝状态映射成稳定文本，供页面
// 与排障使用，不向上游回显响应体。
func upstreamBalanceFailureReason(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized:
		return "invalid_key"
	case http.StatusForbidden:
		return "ip_forbidden"
	case http.StatusTooManyRequests:
		return "rate_limited"
	default:
		return "http_error"
	}
}

// parseUpstreamBalanceResponse 只保留 /v1/usage 响应里的余额字段；统计、
// 模型列表与未知字段全部丢弃，字符串限长，数值必须是有限值。
//
// 响应形状取决于上游 Key 的计费方式：
//   - wallet: remaining 与 balance 保存用户钱包余额；
//   - subscription: remaining 是 daily/weekly/monthly 限额里剩余最小的那个，
//     未配置限额时为 -1；
//   - quota_limited: remaining 是 Key 自身配额的剩余，rate_limits 可能补上
//     5h/1d/7d 窗口。
func parseUpstreamBalanceResponse(body []byte) (map[string]any, error) {
	var response upstreamUsageBalanceResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	// isValid 是 usage 契约的一部分。要求它存在，能防止任意 JSON 对象被
	// 当成余额。
	if response.IsValid == nil {
		return nil, fmt.Errorf("unexpected usage response schema")
	}
	if !*response.IsValid {
		// 实测契约：isValid=false 表示上游把这个 Key 判为无效，不能当成余额落库。
		return nil, errUpstreamBalanceInvalidKey
	}
	data := map[string]any{"is_valid": true}
	// 实测 /v1/usage 没有 unlimited 字段：Key 不限额用 mode:"unrestricted"
	// 表达（本次实测的钱包样本正是 mode=unrestricted + planName=钱包余额）。
	unlimited := response.Mode != nil && *response.Mode == "unrestricted"
	if response.Mode != nil && (*response.Mode == "unrestricted" || *response.Mode == "quota_limited") {
		data["mode"] = *response.Mode
	}
	if token, ok := upstreamBalanceToken(response.Status); ok {
		data["key_status"] = token
	}
	if response.PlanName != nil {
		if planName := sanitizeUpstreamBalanceText(*response.PlanName, upstreamBalanceProbeMaxPlanNameRunes); planName != "" {
			data["plan_name"] = planName
		}
	}
	if unit, ok := upstreamBalanceToken(response.Unit); ok {
		data["unit"] = unit
	}

	remaining, hasRemaining := finiteUpstreamBalanceNumber(response.Remaining)
	if quota := response.Quota; quota != nil {
		if !hasRemaining {
			remaining, hasRemaining = finiteUpstreamBalanceNumber(quota.Remaining)
		}
		if limit, ok := finiteUpstreamBalanceNumber(quota.Limit); ok {
			data["quota_limit"] = limit
		}
		if used, ok := finiteUpstreamBalanceNumber(quota.Used); ok {
			data["quota_used"] = used
		}
	}
	if hasRemaining {
		// 实测钱包场景 remaining 与 balance 同值，两个键都落库：读取侧
		// （SQL 的 COALESCE 与页面的 balance / wallet_balance）两处都在用。
		data["remaining"] = remaining
	}
	// 不限额的判据有两个来源：实测的 mode=unrestricted，以及旧上游用
	// subscription + remaining=-1 的占位写法。负值占位由数值护栏清掉。
	if unlimited || (hasRemaining && response.Subscription != nil && remaining == -1) {
		data["unlimited"] = true
	}
	if balance, ok := finiteUpstreamBalanceNumber(response.Balance); ok {
		data["wallet_balance"] = balance
	}

	windows := make([]map[string]any, 0, upstreamBalanceProbeMaxWindows)
	if subscription := response.Subscription; subscription != nil {
		for _, period := range []struct {
			window string
			used   *float64
			limit  *float64
		}{
			{"daily", subscription.DailyUsageUSD, subscription.DailyLimitUSD},
			{"weekly", subscription.WeeklyUsageUSD, subscription.WeeklyLimitUSD},
			{"monthly", subscription.MonthlyUsageUSD, subscription.MonthlyLimitUSD},
		} {
			// Sub2API 把缺失或非正的限额视为未配置。
			limit, ok := finiteUpstreamBalanceNumber(period.limit)
			if !ok || limit <= 0 {
				continue
			}
			window := map[string]any{"window": period.window, "limit": limit}
			if used, ok := finiteUpstreamBalanceNumber(period.used); ok {
				window["used"] = used
			}
			windows = append(windows, window)
		}
	}
	for _, rateLimit := range response.RateLimits {
		if len(windows) == upstreamBalanceProbeMaxWindows {
			break
		}
		name, nameOK := upstreamBalanceToken(rateLimit.Window)
		limit, limitOK := finiteUpstreamBalanceNumber(rateLimit.Limit)
		if !nameOK || !limitOK || limit <= 0 {
			continue
		}
		window := map[string]any{"window": name, "limit": limit}
		if used, ok := finiteUpstreamBalanceNumber(rateLimit.Used); ok {
			window["used"] = used
		}
		if resetAt, ok := normalizeUpstreamBalanceTime(rateLimit.ResetAt); ok {
			window["reset_at"] = resetAt
		}
		windows = append(windows, window)
	}
	if len(windows) > 0 {
		data["windows"] = windows
	}

	// quota_limited 在顶层声明 Key 过期时间；subscription 在自身对象里声明。
	// 两者不会同时出现在同一个响应里。
	if expiresAt, ok := normalizeUpstreamBalanceTime(response.ExpiresAt); ok {
		data["expires_at"] = expiresAt
	} else if response.Subscription != nil {
		if expiresAt, ok := normalizeUpstreamBalanceTime(response.Subscription.ExpiresAt); ok {
			data["expires_at"] = expiresAt
		}
	}
	applyUpstreamBalanceNumericGuards(data)
	return data, nil
}

// applyUpstreamBalanceNumericGuards 把不适合写成 NUMERIC(20,8) 的数值降级成
// 文本标记：
//   - 绝对值达到 1e11 的余额只保留文本，页面汇总与样本写入都不会溢出；
//   - 不限额的 Key 若用负值占位「无配额」，remaining 不落数值（-1 会被采样
//     与汇总读成负余额）；钱包余额是真实金额，照常保留。
//
// 非 unlimited 的负余额是真实透支（欠费），必须原样保留：它正是停调判定要用的
// 那个数，clamp 到 0 会把「欠了 $3.20」显示成「剩 $0」，把停调理由抹掉。
func applyUpstreamBalanceNumericGuards(data map[string]any) {
	for _, key := range []string{"remaining", "wallet_balance"} {
		value, ok := data[key].(float64)
		if !ok {
			continue
		}
		if math.Abs(value) >= upstreamBalanceProbeMaxNumeric {
			delete(data, key)
			data[key+"_text"] = strconv.FormatFloat(value, 'f', -1, 64)
		}
	}
	if unlimited, _ := data["unlimited"].(bool); unlimited {
		if value, ok := data["remaining"].(float64); ok && value < 0 {
			delete(data, "remaining")
			delete(data, "remaining_text")
		}
	}
}

func finiteUpstreamBalanceNumber(value *float64) (float64, bool) {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return 0, false
	}
	return *value, true
}

// upstreamBalanceToken 接受货币单位、Key 状态或窗口名这类短标识，其余拒绝。
func upstreamBalanceToken(value *string) (string, bool) {
	if value == nil {
		return "", false
	}
	token := strings.TrimSpace(*value)
	if token == "" || len(token) > upstreamBalanceProbeMaxTokenLength {
		return "", false
	}
	for _, r := range token {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return "", false
		}
	}
	return token, true
}

// sanitizeUpstreamBalanceText 让上游自选的展示名保持可打印：控制与格式字符
// （包括 bidi 覆盖符）被移除，结果截到 maxRunes。
func sanitizeUpstreamBalanceText(value string, maxRunes int) string {
	kept := make([]rune, 0, maxRunes)
	for _, r := range strings.TrimSpace(value) {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if len(kept) == maxRunes {
			break
		}
		kept = append(kept, r)
	}
	return strings.TrimSpace(string(kept))
}

func normalizeUpstreamBalanceTime(value *string) (string, bool) {
	if value == nil {
		return "", false
	}
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*value))
	if err != nil || parsed.IsZero() {
		return "", false
	}
	return parsed.UTC().Format(time.RFC3339), true
}
