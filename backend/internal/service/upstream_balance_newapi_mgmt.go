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

// new-api 的「账户管理 API」兜底：当 Key 自身的推理额度读不出有限余额（典型是
// 无限额度套餐，dashboard 账单只回 1e8 哨兵）时，用账号上单独填的账户管理
// token 与 UID 去读真实的账户余额。
//
// 两个字段都放在 accounts.credentials JSON 里，因此零迁移：
//   - newapi_mgmt_token：账户管理 API Key（站点后台的访问令牌）；
//   - newapi_uid：站点用户 ID，new-api 要求 New-Api-User 头与它一致。
//
// token 只用于发请求，不写进快照、日志、错误串或接口返回值；错误串里若出现
// token 一律脱敏成「前 4 位 + …」。
const (
	upstreamNewAPIMgmtTokenCredential = "newapi_mgmt_token"
	upstreamNewAPIMgmtUIDCredential   = "newapi_uid"

	// /api/user/self 是实测可用的账户级余额接口；/api/user/{uid} 是需要浏览器
	// 会话的管理接口（多数站点回 401 BROWSER_SESSION_REQUIRED），只作为个别
	// 部署放开该接口时的兼容尝试。
	upstreamNewAPIMgmtSelfPath = "/api/user/self"
	upstreamNewAPIMgmtUserPath = "/api/user/"

	// new-api 管理接口用这个头声明「以哪个用户身份访问」，缺了会被拒。
	upstreamNewAPIMgmtHeaderUser = "New-Api-User"

	upstreamNewAPIMgmtMaxUIDRunes   = 32
	upstreamNewAPIMgmtMaxTokenRunes = 512
	upstreamNewAPIMgmtMaxBodyBytes  = upstreamNewAPIProbeMaxBodyBytes
)

var (
	errUpstreamNewAPIMgmtNotConfigured = errors.New("new-api management credentials not configured")
	// errUpstreamNewAPIMgmtAuth 表示管理接口本身鉴权失败（401/403）。它与「分组
	// 表里没有这个分组」「令牌列表解析不了」是不同的事：后者是数据问题，前者是
	// 钥匙问题，必须让排障第一眼看到，而不是被下游的 group ratio unavailable 盖住。
	errUpstreamNewAPIMgmtAuth = errors.New("new-api management api authentication failed")
)

// upstreamNewAPIMgmtAuthError 是带可执行提示的鉴权失败错误。调用方既能通过
// errors.Is(err, errUpstreamNewAPIMgmtAuth) 判断「钥匙不对」，又能用
// upstreamNewAPIMgmtAuthHintFromError 取到那句提示（缺哪个 scope / 填成了
// API Key / 该去哪里勾），不必再从错误串里猜。
type upstreamNewAPIMgmtAuthError struct {
	hint  string
	codes string
}

func (e *upstreamNewAPIMgmtAuthError) Error() string {
	return fmt.Sprintf(
		"%s: new-api management api unavailable (%s)",
		errUpstreamNewAPIMgmtAuth.Error(),
		e.codes,
	)
}

func (e *upstreamNewAPIMgmtAuthError) Unwrap() error { return errUpstreamNewAPIMgmtAuth }

// upstreamNewAPIMgmtAuthHintFromError 取出鉴权失败里的可执行提示；不是鉴权失败
// （没配凭据、上游没这个接口、网络错误）时返回空串。
func upstreamNewAPIMgmtAuthHintFromError(err error) string {
	if err == nil {
		return ""
	}
	var authErr *upstreamNewAPIMgmtAuthError
	if errors.As(err, &authErr) {
		return authErr.hint
	}
	return ""
}

// new-api 管理接口拒绝请求时返回的应用层错误码。
const (
	upstreamNewAPIMgmtScopeDeniedCode       = "ACCESS_TOKEN_SCOPE_DENIED"
	upstreamNewAPIMgmtAuthUnauthorizedCode  = "AUTH_UNAUTHORIZED"
	upstreamNewAPIMgmtScopeDeniedDefault    = "profile:read"
	upstreamNewAPIMgmtScopeDeniedExtraScope = "group:read"
)

// upstreamNewAPIMgmtAuthHint 把 401/403 的管理接口答复翻成一句可执行提示。
// 没有它，页面只会看到 self=403 / groups=403，得再回去翻上游响应体才知道是
// 令牌缺 scope 还是填错了钥匙。返回空串表示这不是鉴权失败（不是 401/403）。
//
// 解析的是应用层 JSON（success=false 那层）的 code 与 message_params.scope：
// 同一个 http 码背后是完全不同的两件事，绝不能合并成一句「鉴权失败」。
func upstreamNewAPIMgmtAuthHint(status int, body []byte) string {
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return ""
	}
	var payload struct {
		Code          string `json:"code"`
		Message       string `json:"message"`
		MessageParams struct {
			Scope string `json:"scope"`
		} `json:"message_params"`
	}
	// 响应体可能是 WAF 的 HTML，这时解析失败按「没给细节」处理，仍然给出 403 提示。
	_ = json.Unmarshal(body, &payload)
	switch {
	case status == http.StatusForbidden && payload.Code == upstreamNewAPIMgmtScopeDeniedCode:
		scope := strings.TrimSpace(payload.MessageParams.Scope)
		if scope == "" {
			scope = upstreamNewAPIMgmtScopeDeniedDefault
		}
		return fmt.Sprintf(
			"mgmt auth failed (403 %s): access token lacks scope %q (%q may also be required); grant it under Personal settings -> Access tokens",
			upstreamNewAPIMgmtScopeDeniedCode, scope, upstreamNewAPIMgmtScopeDeniedExtraScope)
	case status == http.StatusUnauthorized &&
		(payload.Code == upstreamNewAPIMgmtAuthUnauthorizedCode ||
			strings.Contains(strings.ToLower(payload.Message), "invalid access token")):
		return fmt.Sprintf(
			"mgmt auth failed (401 %s): the credential is an API key (sk-); a system access token is required",
			upstreamNewAPIMgmtAuthUnauthorizedCode)
	case status == http.StatusForbidden:
		return "mgmt auth failed (403): management token has no permission or is not configured"
	default:
		return "mgmt auth failed (401): access token is not accepted by this site"
	}
}

// upstreamNewAPIMgmtUserResponse 是 GET /api/user/self 的响应。quota / used_quota
// 的单位都是站点的 quota 点，需要按 /api/status 的 quota_per_unit 换算成美元。
type upstreamNewAPIMgmtUserResponse struct {
	Success *bool `json:"success"`
	Data    *struct {
		ID        *float64 `json:"id"`
		Username  *string  `json:"username"`
		Quota     *float64 `json:"quota"`
		UsedQuota *float64 `json:"used_quota"`
		// Group 是该令牌所属分组名；m50-05 用它到 /api/user/self/groups 查
		// 分组 ratio。余额解析不需要它，缺失时不影响余额。
		Group *string `json:"group"`
	} `json:"data"`
}

// upstreamNewAPIMgmtCredentials 读取账户管理 API 的两个可选字段。两者都填了
// 才算启用；任一为空时行为与升级前完全一致。
func upstreamNewAPIMgmtCredentials(account *Account) (token, uid string, ok bool) {
	if account == nil {
		return "", "", false
	}
	token = strings.TrimSpace(account.GetCredential(upstreamNewAPIMgmtTokenCredential))
	uid = strings.TrimSpace(account.GetCredential(upstreamNewAPIMgmtUIDCredential))
	if token == "" || uid == "" {
		return "", "", false
	}
	if len(token) > upstreamNewAPIMgmtMaxTokenRunes || len(uid) > upstreamNewAPIMgmtMaxUIDRunes {
		return "", "", false
	}
	return token, uid, true
}

// redactUpstreamSecret 把可能出现在错误文本里的凭据替换成「前 4 位 + …」。
func redactUpstreamSecret(text, secret string) string {
	if text == "" || secret == "" || !strings.Contains(text, secret) {
		return text
	}
	masked := "…"
	if len(secret) >= 4 {
		masked = secret[:4] + "…"
	}
	return strings.ReplaceAll(text, secret, masked)
}

// parseUpstreamNewAPIMgmtUserBalance 把管理接口的 quota / used_quota 换算成与
// 其它余额来源相同的 USD 键。quota 是剩余额度，used_quota 是已用额度，两者
// 同单位；这里读到的 remaining 是真实余额，不是 new-api 的 1e8 哨兵。
//
// quota 为 0 或负数是合法答复而不是解析失败：余额用尽、账户欠费透支正是本功能
// 要抓的状态。旧实现 `remaining < 0` 直接当失败丢掉，把欠费账号探成了
// 「读不到余额」，于是永远不会停调。这里原样换算成美元，绝不 clamp 到 0。
func parseUpstreamNewAPIMgmtUserBalance(body []byte, quotaPerUnit float64, uid string) (map[string]any, error) {
	var response upstreamNewAPIMgmtUserResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	if response.Success != nil && !*response.Success {
		return nil, fmt.Errorf("new-api management api returned success=false")
	}
	if response.Data == nil {
		return nil, fmt.Errorf("unexpected new-api user response schema")
	}
	ratio := upstreamNewAPIQuotaPerUnitDefault
	assumed := true
	if quotaPerUnit > 0 && !math.IsNaN(quotaPerUnit) && !math.IsInf(quotaPerUnit, 0) {
		ratio, assumed = quotaPerUnit, false
	}
	remaining, ok := finiteUpstreamBalanceNumber(response.Data.Quota)
	if !ok {
		return nil, fmt.Errorf("new-api user response carries no account quota")
	}
	data := map[string]any{
		"is_valid": true, "unit": "USD", "unit_assumed": assumed, "quota_per_unit": ratio,
		"source": "mgmt_api", "wallet_unit": "USD",
		"remaining": remaining / ratio,
	}
	// 余额为 0 或为负时账户钱包不是「可用」状态：写成 available 会让页面在
	// 欠费时照旧显示绿色钱包，与「已停调」自相矛盾。
	data["wallet_status"] = upstreamBalanceWalletStatusFor(remaining / ratio)
	if used, hasUsed := finiteUpstreamBalanceNumber(response.Data.UsedQuota); hasUsed && used >= 0 {
		usedUSD := used / ratio
		data["used"] = usedUSD
		// 读取侧沿用 quota_used/quota_limit 两个键画「套餐与额度」区块。
		data["quota_used"] = usedUSD
		data["quota_limit"] = (remaining + used) / ratio
	} else {
		data["quota_limit"] = remaining / ratio
	}
	// UID 不是秘密，写进快照便于核对是哪套凭据读到的余额。
	if uid != "" {
		data["mgmt_uid"] = uid
	}
	applyUpstreamBalanceNumericGuards(data)
	return data, nil
}

// fetchUpstreamMgmtEndpoint 是账户管理接口的 GET：与余额兜底共用同一套传输
// 画像、代理与 TLS 画像，但鉴权用账号单独填的管理 token，并带上 New-Api-User。
// 不套账号的自定义请求头，避免把推理 Key 的定制头带进管理接口。
func (s *UpstreamBillingProbeService) fetchUpstreamMgmtEndpoint(
	ctx context.Context,
	account *Account,
	proxyURL, requestURL, token, uid string,
	maxBodyBytes int,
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
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(upstreamNewAPIMgmtHeaderUser, uid)
	var tlsProfile *tlsfingerprint.Profile
	if s.accountTestService.tlsFPProfileService != nil {
		tlsProfile = s.accountTestService.tlsFPProfileService.ResolveTLSProfile(account)
	}
	resp, err := s.accountTestService.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		// 传输错误文本可能带上请求 URL；直接换成稳定文本，绝不回显 token。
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

// fetchNewAPIMgmtAccountBalance 用账户管理凭据读真实余额。首选
// /api/user/self，失败再试 /api/user/{uid}；两个 HTTP 码都会记进返回的说明串，
// 方便页面/排障知道到底哪条路走通了。token 不进任何错误文本。
func (s *UpstreamBillingProbeService) fetchNewAPIMgmtAccountBalance(
	ctx context.Context,
	account *Account,
	proxyURL, baseURL string,
	quotaPerUnit float64,
	now time.Time,
) (map[string]any, string, error) {
	token, uid, ok := upstreamNewAPIMgmtCredentials(account)
	if !ok {
		return nil, "", errUpstreamNewAPIMgmtNotConfigured
	}
	selfReply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
		upstreamSiteRootURL(baseURL, upstreamNewAPIMgmtSelfPath), token, uid, upstreamNewAPIMgmtMaxBodyBytes, now)
	codes := fmt.Sprintf("self=%d", selfReply.status)
	authHint := ""
	if selfReply.failure == "" && selfReply.status >= 200 && selfReply.status < 300 {
		if data, err := parseUpstreamNewAPIMgmtUserBalance(selfReply.body, quotaPerUnit, uid); err == nil {
			return data, codes, nil
		} else {
			codes = redactUpstreamSecret(codes+" parse:"+err.Error(), token)
		}
	} else if hint := upstreamNewAPIMgmtAuthHint(selfReply.status, selfReply.body); hint != "" {
		// 鉴权失败单独成句，不并进下面的 user=… 码串：两个端点都 403 时，把
		// 「缺哪个 scope」放在最前面才排得动。
		authHint = hint
		codes = redactUpstreamSecret(codes+" "+hint, token)
	}
	userReply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
		upstreamSiteRootURL(baseURL, upstreamNewAPIMgmtUserPath+url.PathEscape(uid)), token, uid, upstreamNewAPIMgmtMaxBodyBytes, now)
	codes += fmt.Sprintf(" user=%d", userReply.status)
	if userReply.failure == "" && userReply.status >= 200 && userReply.status < 300 {
		if data, err := parseUpstreamNewAPIMgmtUserBalance(userReply.body, quotaPerUnit, uid); err == nil {
			return data, codes, nil
		} else {
			codes = redactUpstreamSecret(codes+" parse:"+err.Error(), token)
		}
	} else if authHint == "" {
		if hint := upstreamNewAPIMgmtAuthHint(userReply.status, userReply.body); hint != "" {
			authHint = hint
			codes = redactUpstreamSecret(codes+" "+hint, token)
		}
	}
	if userReply.failure != "" {
		codes += " " + userReply.failure
	}
	failure := fmt.Errorf("new-api management api unavailable (%s)", redactUpstreamSecret(codes, token))
	if authHint != "" {
		// 用一个带提示的错误类型包一层：调用方 errors.Is(err, errUpstreamNewAPIMgmtAuth)
		// 就能把「钥匙不对」和「上游没这个接口」分开（前者不该触发余额侧的重试退避），
		// upstreamNewAPIMgmtAuthHintFromError 还能拿到那句可执行提示。
		failure = &upstreamNewAPIMgmtAuthError{hint: authHint, codes: redactUpstreamSecret(codes, token)}
	}
	return nil, codes, failure
}
