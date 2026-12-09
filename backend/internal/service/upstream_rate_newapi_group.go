package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// new-api 的「上游声明倍率」按口径 A 取「渠道所属分组的 ratio」：
//   - GET /api/token/           → 按账号自己的推理 Key 精确匹配那条令牌，取它的 group
//   - GET /api/user/self        → data.group（用户默认分组，仅作兜底）
//   - GET /api/user/self/groups → data[group].ratio（分组倍率，一个浮点数）
//
// 为什么优先 /api/token/：实测 /api/user/self 的 group 可能是 default，而
// groups 列表里根本没有 default；令牌列表则每条都带 group，且同一站点的不同
// 渠道 Key 也可能属于不同分组。只有令牌列表取不到时才退回用户默认分组。
//
// 三个接口都要账户管理凭据（m50-04 的 newapi_mgmt_token + newapi_uid），因为
// 推理 Key 打这些接口一律 401。不接 /api/pricing 的逐模型倍率（口径 A 明确不要）。
//
// 结果只写进探测快照（并随采样落到 upstream_monitor_state.last_rate），绝不写回
// accounts.rate_multiplier；调度侧还会显式忽略这个来源（见
// openAIFreshUpstreamBillingRate），避免上游自报的倍数改变选号权重。
const (
	// upstreamNewAPIMgmtGroupsPath 是分组倍率列表；与 /api/user/self 同域同鉴权。
	upstreamNewAPIMgmtGroupsPath = "/api/user/self/groups"

	// upstreamNewAPIMgmtTokensPath 列出该用户自己的令牌。每条都有 key（完整明文，
	// 只在内存里与账号 api_key 比较）与 group；按 key 匹配比按名字匹配可靠（站点
	// 允许重名）。
	upstreamNewAPIMgmtTokensPath = "/api/token/"

	upstreamNewAPITokenPageSize = 100
	upstreamNewAPITokenMaxPages = 20

	// upstreamNewAPITokenListMaxBodyBytes 给令牌列表单独放宽响应体上限：一页
	// 100 条令牌带 model_limits 等字段时会超过通用探测的 64KB，被当成
	// response_too_large 后只能退回用户默认分组（常常是 default → NULL）。
	upstreamNewAPITokenListMaxBodyBytes = 256 << 10

	// upstreamNewAPIRateSourceValue 标记这份倍率的来源口径，写进快照 data，
	// 便于页面/排障核对「这个数是分组 ratio，不是某个模型的 model_ratio」。
	upstreamNewAPIRateSourceValue = "newapi_group_ratio"

	// upstreamNewAPIRateUnavailableReason 是取不到分组倍率时的稳定错误前缀。
	// 后面会附上各端点的 http 码（tokens=… self=… groups=…），绝不回显 token。
	upstreamNewAPIRateUnavailableReason = "rate: group ratio unavailable"

	upstreamNewAPIRateMaxGroupRunes = 64
)

// upstreamNewAPIMgmtGroupEntry 是 /api/user/self/groups 里一个分组的定义。
type upstreamNewAPIMgmtGroupEntry struct {
	Desc  *string  `json:"desc"`
	Ratio *float64 `json:"ratio"`
}

// upstreamNewAPIMgmtGroupsResponse 是 GET /api/user/self/groups 的响应。
type upstreamNewAPIMgmtGroupsResponse struct {
	Success *bool                                   `json:"success"`
	Data    map[string]upstreamNewAPIMgmtGroupEntry `json:"data"`
}

// parseUpstreamNewAPIMgmtUserGroup 读取 GET /api/user/self 的 data.group。
func parseUpstreamNewAPIMgmtUserGroup(body []byte) (string, error) {
	var response upstreamNewAPIMgmtUserResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if response.Success != nil && !*response.Success {
		return "", fmt.Errorf("new-api management api returned success=false")
	}
	if response.Data == nil {
		return "", fmt.Errorf("unexpected new-api user response schema")
	}
	group := ""
	if response.Data.Group != nil {
		group = strings.TrimSpace(*response.Data.Group)
	}
	if group == "" {
		return "", fmt.Errorf("new-api user response carries no group")
	}
	return group, nil
}

// parseUpstreamNewAPIMgmtGroupRatio 从 groups 响应里取 data[group].ratio。
// 分组不存在、ratio 缺失或不是有限非负数都算取不到：绝不返回 0/1.0 伪装。
func parseUpstreamNewAPIMgmtGroupRatio(body []byte, group string) (float64, string, error) {
	var response upstreamNewAPIMgmtGroupsResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return 0, "", err
	}
	if response.Success != nil && !*response.Success {
		return 0, "", fmt.Errorf("new-api management api returned success=false")
	}
	entry, ok := response.Data[group]
	if !ok {
		return 0, "", fmt.Errorf("new-api group %q is not listed", group)
	}
	ratio, ok := finiteUpstreamBalanceNumber(entry.Ratio)
	if !ok || ratio < 0 {
		return 0, "", fmt.Errorf("new-api group %q carries no usable ratio", group)
	}
	desc := ""
	if entry.Desc != nil {
		desc = sanitizeUpstreamBalanceText(*entry.Desc, upstreamNewAPIRateMaxGroupRunes)
	}
	return ratio, desc, nil
}

// upstreamNewAPITokenEntry 是 GET /api/token/ 返回的一条令牌。key 只在内存里与
// 账号自己的推理 Key 比较，绝不写进日志、快照、错误串或接口返回。
//
// 注意 key 不一定是明文：部分 new-api 部署（实测 zzone）会把 key 掩码后返回
// （如 sk-99wj****7s9Q），只有前 4 + 后 4 位可见。匹配口径见
// upstreamNewAPITokenKeyMatches / upstreamNewAPITokenKeyMaskMatches。
type upstreamNewAPITokenEntry struct {
	Key   *string `json:"key"`
	Group *string `json:"group"`
}

// upstreamNewAPITokensResponse 是 GET /api/token/?p=&size= 的响应（分页）。
type upstreamNewAPITokensResponse struct {
	Success *bool                      `json:"success"`
	Data    []upstreamNewAPITokenEntry `json:"data"`
	Total   *float64                   `json:"total"`
}

// parseUpstreamNewAPITokens 解析一页令牌，返回条目与该用户的令牌总数（缺省等于
// 本页条数）。只读 key/group 两个字段，其它字段一律丢弃。
func parseUpstreamNewAPITokens(body []byte) ([]upstreamNewAPITokenEntry, int, error) {
	var response upstreamNewAPITokensResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, 0, err
	}
	if response.Success != nil && !*response.Success {
		return nil, 0, fmt.Errorf("new-api token api returned success=false")
	}
	total := len(response.Data)
	if value, ok := finiteUpstreamBalanceNumber(response.Total); ok && value >= 0 {
		total = int(value)
	}
	return response.Data, total, nil
}

// upstreamNewAPITokenKeyMatches 比较账号的推理 Key 与令牌列表里的 key：两边都
// 去掉可选的 sk- 前缀后全等比较（站点存的前缀不统一，键值本身大小写敏感）。
// 这是明文站点的快路径；掩码站点走 upstreamNewAPITokenKeyMaskMatches。
func upstreamNewAPITokenKeyMatches(accountKey, tokenKey string) bool {
	return strings.TrimPrefix(strings.TrimSpace(accountKey), "sk-") ==
		strings.TrimPrefix(strings.TrimSpace(tokenKey), "sk-")
}

// upstreamNewAPITokenMaskEdge 是掩码 key 两侧保留的可见字符数。new-api 的掩码
// 形如 sk-99wj****7s9Q：去掉前缀后可见前 4 + 后 4 位，中间固定是星号。
const upstreamNewAPITokenMaskEdge = 4

// upstreamNewAPITokenKeyMaskMatches 判断令牌列表里那条**被掩码**的 key 是否可能
// 属于账号的推理 Key。部分 new-api 部署不返回明文 key，只返回掩码，此时全等比较
// 必然失败，倍率会误判成「取不到」。
//
// 口径（宁可漏判不可错判）：两边去掉 sk- 前缀后，掩码必须满足「前 4 + 后 4 可见、
// 中间全是 *」，再与账号 Key 的前 4 / 后 4 位比较。掩码命中不等于确认——调用方
// （fetchNewAPIUpstreamTokenGroup）要求整份令牌列表里**唯一命中**才采用，命中 0 个
// 或多个都按未命中处理。
func upstreamNewAPITokenKeyMaskMatches(accountKey, tokenKey string) bool {
	masked := strings.TrimPrefix(strings.TrimSpace(tokenKey), "sk-")
	if !strings.Contains(masked, "*") {
		return false
	}
	plain := strings.TrimPrefix(strings.TrimSpace(accountKey), "sk-")
	if strings.Contains(plain, "*") {
		return false
	}
	if len(masked) <= 2*upstreamNewAPITokenMaskEdge || len(plain) < 2*upstreamNewAPITokenMaskEdge {
		return false
	}
	prefix := masked[:upstreamNewAPITokenMaskEdge]
	suffix := masked[len(masked)-upstreamNewAPITokenMaskEdge:]
	if strings.Contains(prefix, "*") || strings.Contains(suffix, "*") {
		return false
	}
	for _, r := range masked[upstreamNewAPITokenMaskEdge : len(masked)-upstreamNewAPITokenMaskEdge] {
		if r != '*' {
			return false
		}
	}
	return strings.HasPrefix(plain, prefix) && strings.HasSuffix(plain, suffix)
}

// upstreamNewAPITokensURL 把分页参数拼到站点根的 /api/token/ 上。不能直接交给
// upstreamSiteRootURL：那里会按 Path 编码，问号会被百分号转义。
func upstreamNewAPITokensURL(baseURL string, page, size int) string {
	return fmt.Sprintf("%s?p=%d&size=%d",
		upstreamSiteRootURL(baseURL, upstreamNewAPIMgmtTokensPath), page, size)
}

// fetchNewAPIUpstreamTokenGroup 按账号自己的推理 Key 在令牌列表里找到那条令牌，
// 返回它所属分组名。total 大于本页条数时继续翻页（上限 upstreamNewAPITokenMaxPages
// 页）。返回最后一次 http 码（不含令牌）用于错误串。
//
// 匹配两段：
//  1. 明文快路径：任意一页上全等命中即返回（保留原行为，命中即停）。
//  2. 掩码兜底：站点只返回掩码 key（sk-99wj****7s9Q）时全等必然失败。此时收集整份
//     列表里所有掩码命中，**唯一命中才采用**；命中 0 个或多个都按未命中处理，交给
//     调用方退回 /api/user/self 的用户默认分组，错误串口径不变。
func (s *UpstreamBillingProbeService) fetchNewAPIUpstreamTokenGroup(
	ctx context.Context,
	account *Account,
	proxyURL, baseURL, token, uid, accountKey string,
	now time.Time,
) (string, int, error) {
	lastStatus := 0
	maskedGroups := make([]string, 0, 2)
	for page := 1; page <= upstreamNewAPITokenMaxPages; page++ {
		reply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
			upstreamNewAPITokensURL(baseURL, page, upstreamNewAPITokenPageSize),
			token, uid, upstreamNewAPITokenListMaxBodyBytes, now)
		lastStatus = reply.status
		if reply.failure != "" || reply.status < 200 || reply.status >= 300 {
			return "", lastStatus, fmt.Errorf("new-api token list unavailable")
		}
		entries, total, err := parseUpstreamNewAPITokens(reply.body)
		if err != nil {
			return "", lastStatus, fmt.Errorf("new-api token list unparsable")
		}
		for _, entry := range entries {
			if entry.Key == nil || entry.Group == nil {
				continue
			}
			group := strings.TrimSpace(*entry.Group)
			if upstreamNewAPITokenKeyMatches(accountKey, *entry.Key) {
				if group != "" {
					return group, lastStatus, nil
				}
				continue
			}
			if group != "" && upstreamNewAPITokenKeyMaskMatches(accountKey, *entry.Key) {
				maskedGroups = append(maskedGroups, group)
			}
		}
		if len(entries) == 0 || total <= page*upstreamNewAPITokenPageSize {
			break
		}
	}
	// 掩码只能确认「前 4 + 后 4」，必须唯一命中才敢认；多命中说明掩码在该站点不够
	// 区分，宁可退回兜底也不猜。
	if len(maskedGroups) == 1 {
		return maskedGroups[0], lastStatus, nil
	}
	return "", lastStatus, nil
}

// upstreamNewAPIRateTarget 解析分组倍率请求的目标：站点根地址与代理。口径与
// fetchBilling / fetchBalance 相同，只是这里不打模型端点，走站点根的 /api/user。
func (s *UpstreamBillingProbeService) upstreamNewAPIRateTarget(account *Account) (string, string, error) {
	if s == nil || s.accountTestService == nil {
		return "", "", errors.New("transport_unavailable")
	}
	baseURL := account.GetCredential("base_url")
	if account.RoutesProtocolByInbound() && account.IsAdaptiveAPIProtocol() {
		baseURL = account.GetCNProtocolBaseURL(APIProtocolChatCompletions)
	}
	if upstreamBillingProbeTargetIsOfficialAPI(baseURL) {
		return "", "", errors.New("official api target")
	}
	normalized, err := s.accountTestService.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", "", errors.New("invalid_base_url")
	}
	proxyURL := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return "", "", errors.New("proxy_unavailable")
		}
		if account.Proxy.ID != *account.ProxyID {
			return "", "", ErrUpstreamBillingProbeIdentityChanged
		}
		proxyURL = account.Proxy.URL()
	}
	return normalized, proxyURL, nil
}

// fetchNewAPIUpstreamGroupRate 读一次 new-api 的「上游声明倍率」= 分组 ratio。
// 返回 ready-to-store 的倍率数据、各端点 http 码（tokens=… self=… groups=…，
// 用于排障与快照错误串）以及最后一个非 2xx 的状态码。管理 token 与令牌列表里
// 的完整 key 只用于请求/比较，绝不进数据或错误串。
func (s *UpstreamBillingProbeService) fetchNewAPIUpstreamGroupRate(
	ctx context.Context,
	account *Account,
	now time.Time,
) (map[string]any, string, int, error) {
	token, uid, ok := upstreamNewAPIMgmtCredentials(account)
	if !ok {
		return nil, "", 0, errUpstreamNewAPIMgmtNotConfigured
	}
	baseURL, proxyURL, err := s.upstreamNewAPIRateTarget(account)
	if err != nil {
		return nil, "", 0, err
	}

	codes := make([]string, 0, 4)
	group := ""
	groupErr := ""
	lastStatus := 0

	// ① 首选：按账号自己的推理 Key 精确匹配 /api/token/ 里那条令牌，拿它自己的
	// 分组。用户默认分组（/api/user/self）实测可能不在 groups 列表里（default），
	// 且同站点不同渠道的 Key 可能分属不同分组。
	accountKey := strings.TrimSpace(account.GetCredential("api_key"))
	if accountKey == "" {
		codes = append(codes, "tokens=no-key")
	} else {
		tokenGroup, status, tokenErr := s.fetchNewAPIUpstreamTokenGroup(
			ctx, account, proxyURL, baseURL, token, uid, accountKey, now)
		lastStatus = status
		codes = append(codes, fmt.Sprintf("tokens=%d", status))
		if tokenErr == nil && tokenGroup != "" {
			group = tokenGroup
		} else if tokenErr != nil {
			groupErr = "token list:" + tokenErr.Error()
		}
	}

	// ② 兜底：/api/user/self 的 data.group（该用户默认分组）。
	if group == "" {
		selfReply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
			upstreamSiteRootURL(baseURL, upstreamNewAPIMgmtSelfPath), token, uid,
			upstreamNewAPIMgmtMaxBodyBytes, now)
		lastStatus = selfReply.status
		code := fmt.Sprintf("self=%d", selfReply.status)
		if selfReply.failure != "" {
			code += " " + selfReply.failure
		}
		codes = append(codes, code)
		if selfReply.failure == "" && selfReply.status >= 200 && selfReply.status < 300 {
			if parsed, parseErr := parseUpstreamNewAPIMgmtUserGroup(selfReply.body); parseErr == nil {
				group = parsed
			} else if groupErr == "" {
				groupErr = "group:" + parseErr.Error()
			}
		} else if groupErr == "" {
			groupErr = "user group unavailable"
		}
	}

	if group == "" {
		if groupErr == "" {
			groupErr = "group:no usable group"
		}
		detail := redactUpstreamSecret(strings.Join(codes, " ")+" "+groupErr, token)
		return nil, detail, lastStatus,
			fmt.Errorf("new-api account group unavailable (%s)", detail)
	}

	groupsReply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
		upstreamSiteRootURL(baseURL, upstreamNewAPIMgmtGroupsPath), token, uid, upstreamNewAPIMgmtMaxBodyBytes, now)
	lastStatus = groupsReply.status
	code := fmt.Sprintf("groups=%d", groupsReply.status)
	if groupsReply.failure != "" {
		code += " " + groupsReply.failure
	}
	codes = append(codes, code)
	if groupsReply.failure != "" || groupsReply.status < 200 || groupsReply.status >= 300 {
		detail := redactUpstreamSecret(strings.Join(codes, " "), token)
		return nil, detail, groupsReply.status,
			fmt.Errorf("new-api group ratios unavailable (%s)", detail)
	}
	ratio, desc, err := parseUpstreamNewAPIMgmtGroupRatio(groupsReply.body, group)
	if err != nil {
		detail := redactUpstreamSecret(strings.Join(codes, " ")+" ratio:"+err.Error(), token)
		return nil, detail, groupsReply.status,
			fmt.Errorf("new-api group ratios unavailable (%s)", detail)
	}

	// 与 Sub2API 契约同形：billing_scope=token、无高峰倍率，resolved/effective
	// 都等于分组 ratio。这样账户表的「上游声明倍率」与监控页的倍率列无需改前端
	// 就能显示这个数，采样器也会按 effective_rate_multiplier 落进 last_rate。
	// ratio 以原始浮点写入，不四舍五入。
	data := map[string]any{
		"billing_scope":             "token",
		"group_rate_multiplier":     ratio,
		"resolved_rate_multiplier":  ratio,
		"effective_rate_multiplier": ratio,
		"peak_rate_enabled":         false,
		"ratio":                     ratio,
		"group_name":                group,
		"source":                    upstreamNewAPIRateSourceValue,
		"observed_at":               now.UTC().Format(time.RFC3339),
	}
	if desc != "" {
		data["group_description"] = desc
	}
	return data, strings.Join(codes, " "), http.StatusOK, nil
}

// newAPIUpstreamGroupRateSnapshot 把一次成功读到的分组 ratio 包成倍率快照。
// 与 /v1/sub2api/billing 的成功快照同形，读取侧与采样器都不用改动。
func newAPIUpstreamGroupRateSnapshot(data map[string]any, intervalMinutes int, now time.Time) *UpstreamBillingProbeSnapshot {
	return &UpstreamBillingProbeSnapshot{
		Status:        UpstreamBillingProbeStatusOK,
		UpstreamKind:  upstreamKindNewAPI,
		Data:          data,
		ReceivedAt:    probeTimePtr(now),
		FreshUntil:    probeTimePtr(now.Add(2 * time.Duration(intervalMinutes) * time.Minute)),
		LastAttemptAt: now,
		NextProbeAt:   now.Add(nextProbeDelay(intervalMinutes, 0)),
		HTTPStatus:    http.StatusOK,
	}
}

// upstreamNewAPIRateUnavailableSnapshot 构造「分组倍率取不到」时的倍率快照。
// 它绝不把账号判成 failed（倍率只是可选元数据），也绝不影响余额段：
//   - 从未读到过倍率：Data 留空，读取侧显示「—」，错误串写清各端点 http 码；
//   - 曾经读到过：保留上一份数据与时间戳，读取侧按 fresh_until 显示为过期，
//     而不是把真实倍率抹成 0 或 1.0。
func upstreamNewAPIRateUnavailableSnapshot(
	previous *UpstreamBillingProbeSnapshot,
	intervalMinutes int,
	now time.Time,
	statusCode int,
	reason string,
) *UpstreamBillingProbeSnapshot {
	nextProbeAt := now.Add(nextProbeDelay(intervalMinutes, 0))
	snapshot := &UpstreamBillingProbeSnapshot{
		Status:          UpstreamBillingProbeStatusUnsupported,
		LastAttemptAt:   now,
		NextProbeAt:     nextProbeAt,
		FailureCount:    1,
		HTTPStatus:      statusCode,
		LastError:       reason,
		RateNextProbeAt: probeTimePtr(nextProbeAt),
	}
	if previous == nil {
		return snapshot
	}
	snapshot.UpstreamKind = previous.UpstreamKind
	snapshot.FailureCount = previous.FailureCount + 1
	if previous.Status == UpstreamBillingProbeStatusOK && len(previous.Data) > 0 {
		snapshot.Status = previous.Status
		snapshot.Data = previous.Data
		snapshot.ReceivedAt = previous.ReceivedAt
		snapshot.FreshUntil = previous.FreshUntil
	}
	return snapshot
}
