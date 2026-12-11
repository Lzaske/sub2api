package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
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
// ratio 实测有两种写法：数字 0.26，以及数字字符串 "1"（远桥云），两种都要认。
// desc 只是展示文本，写成数字/布尔时按「没给」处理，不让它拖垮整张表。
type upstreamNewAPIMgmtGroupEntry struct {
	Desc  upstreamNewAPIText  `json:"desc"`
	Ratio upstreamNewAPIRatio `json:"ratio"`
}

// upstreamNewAPIText 是分组描述这类「可有可无的展示文本」。上游偶尔把本该是
// 字符串的字段写成数字，这里一律当没给，而不是让 json.Unmarshal 把整表打回。
type upstreamNewAPIText struct {
	Value string
	Valid bool
}

func (t *upstreamNewAPIText) UnmarshalJSON(raw []byte) error {
	t.Value, t.Valid = "", false
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '"' {
		return nil
	}
	var quoted string
	if err := json.Unmarshal(trimmed, &quoted); err != nil {
		return nil
	}
	t.Value, t.Valid = quoted, true
	return nil
}

// upstreamNewAPIRatio 是分组 ratio 的容错解析结果。单个分组写错绝不能让整张
// 分组表反序列化失败（实测远桥云 data.auto.ratio 是字符串 "1"，直接把整表打回），
// 因此这里不返回解析错误，只把这一组标成不可用。
type upstreamNewAPIRatio struct {
	Value float64
	// Valid 表示这一组确实给出了有限数值。缺字段、null、非数字字符串、布尔或
	// 对象一律为 false；调用方据此报「不可用」，绝不伪装成 0 或 1。
	Valid bool
}

// UnmarshalJSON 同时接受 JSON 数字与数字字符串：先去掉字符串引号，再统一交给
// strconv.ParseFloat。无法识别时只清零本组，不影响同表其它分组。
func (r *upstreamNewAPIRatio) UnmarshalJSON(raw []byte) error {
	r.Value = 0
	r.Valid = false
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	text := string(trimmed)
	if trimmed[0] == '"' {
		var quoted string
		if err := json.Unmarshal(trimmed, &quoted); err != nil {
			return nil
		}
		text = strings.TrimSpace(quoted)
	}
	// 只放行十进制：strconv.ParseFloat 还会接受 0x1p-2 这类十六进制浮点，
	// 上游的分组倍率不会长成那样，宁可判不可用也不猜。
	if strings.ContainsAny(text, "xXpP_") {
		return nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	r.Value, r.Valid = value, true
	return nil
}

// upstreamNewAPIMgmtGroupsResponse 是 GET /api/user/self/groups 的响应。
// data 的每个分组先按原始 JSON 收下，再逐个解码：单个分组写成字符串或字段
// 类型不对，只让那一组不可用，不会连累整张表。
type upstreamNewAPIMgmtGroupsResponse struct {
	Success *bool                      `json:"success"`
	Data    map[string]json.RawMessage `json:"data"`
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

// parseUpstreamNewAPIGroupNames 把一个 group 字段拆成分组名列表。实测合聚 API
// （cdn.hejuapi.com）的令牌 group 是数组字面量的字符串：
//
//	"group": "[\"GPT Pro Max\",\"GPT K12\",\"GPT-image-2\"]"
//
// 整串拿去查 groups 表必然 miss。这里拆成多个名字；首字符不是 '[' 的按单名
// 处理（老站点行为不变），坏数组字面量退回整串当单名，绝不 panic。
func parseUpstreamNewAPIGroupNames(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if trimmed[0] != '[' {
		return []string{trimmed}
	}
	var names []string
	if err := json.Unmarshal([]byte(trimmed), &names); err != nil {
		return []string{trimmed}
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if cleaned := strings.TrimSpace(name); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseUpstreamNewAPIMgmtGroupRatios 从 groups 响应里一次查多个分组名。
//
// 返回可用分组的**最大**比值（多分组按最坏情况展示，避免低估成本）、每个可用
// 分组的 名字→比值、非空描述，以及没查到的名字。只要有一个可用就不报错；全部
// 查不到才报错，且错误串逐个列出缺失的名字，排障时能直接看出是哪几个名字不对。
func parseUpstreamNewAPIMgmtGroupRatios(
	body []byte,
	names []string,
) (float64, map[string]float64, []string, []string, error) {
	if len(names) == 0 {
		return 0, nil, nil, nil, fmt.Errorf("new-api group names are empty")
	}
	var response upstreamNewAPIMgmtGroupsResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return 0, nil, nil, nil, err
	}
	if response.Success != nil && !*response.Success {
		return 0, nil, nil, nil, fmt.Errorf("new-api management api returned success=false")
	}
	ratios := make(map[string]float64, len(names))
	descs := make([]string, 0, len(names))
	missing := make([]string, 0, len(names))
	absent := 0
	for _, name := range names {
		raw, ok := response.Data[name]
		if !ok {
			absent++
			missing = append(missing, name)
			continue
		}
		var entry upstreamNewAPIMgmtGroupEntry
		if err := json.Unmarshal(raw, &entry); err != nil || !entry.Ratio.Valid || entry.Ratio.Value < 0 {
			// 分组值不是对象（例如 "notobject"）或 ratio 不可用：只这一组算缺失。
			missing = append(missing, name)
			continue
		}
		ratios[name] = entry.Ratio.Value
		if entry.Desc.Valid {
			if text := sanitizeUpstreamBalanceText(entry.Desc.Value, upstreamNewAPIRateMaxGroupRunes); text != "" {
				descs = append(descs, text)
			}
		}
	}
	if len(ratios) > 0 {
		maxRatio := -1.0
		for _, value := range ratios {
			if value > maxRatio {
				maxRatio = value
			}
		}
		return maxRatio, ratios, descs, missing, nil
	}
	if len(names) == 1 {
		if absent == 1 {
			return 0, nil, nil, missing, fmt.Errorf("new-api group %q is not listed", names[0])
		}
		return 0, nil, nil, missing, fmt.Errorf("new-api group %q carries no usable ratio", names[0])
	}
	return 0, nil, nil, missing, fmt.Errorf("new-api groups %s are not listed or carry no usable ratio",
		upstreamNewAPIQuoteGroupNames(missing))
}

// upstreamNewAPIQuoteGroupNames 把分组名逐个加引号连接，用于错误串里列出缺失项。
func upstreamNewAPIQuoteGroupNames(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, strconv.Quote(name))
	}
	return strings.Join(quoted, ", ")
}

// parseUpstreamNewAPIMgmtGroupRatio 是单名版本，错误口径与旧行为逐字一致。
// 分组不存在、ratio 缺失或不是有限非负数都算取不到：绝不返回 0/1.0 伪装。
func parseUpstreamNewAPIMgmtGroupRatio(body []byte, group string) (float64, string, error) {
	ratio, _, descs, _, err := parseUpstreamNewAPIMgmtGroupRatios(body, []string{group})
	if err != nil {
		return 0, "", err
	}
	desc := ""
	if len(descs) > 0 {
		desc = descs[0]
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
// data 有两种形态，实测都属于正常部署：
//   - 数组：[{...},{...}]（老站点，总数写在顶层 total）；
//   - 对象：{"items":[...],"page":1,"page_size":100,"total":10}
//     （zzone / hejuapi / 远桥云，总数在 data.total）。
//
// 只接受数组会让对象形态必然解析失败，整条倍率路径就断在掩码比较之前。
type upstreamNewAPITokensResponse struct {
	Success *bool                   `json:"success"`
	Data    upstreamNewAPITokenPage `json:"data"`
	// Total 只对数组形态有效；对象形态的总数在 data.total，不使用本字段。
	Total *float64 `json:"total"`
}

// upstreamNewAPITokenPage 同时容纳 data 的两种形态，并记住收到的是哪一种：
// 分页判断该读哪个 total 取决于形态，不能混用。
type upstreamNewAPITokenPage struct {
	Items []upstreamNewAPITokenEntry
	Total *float64
	// Enveloped 表示 data 是 {"items",...} 对象形态（总数在 data.total）。
	Enveloped bool
}

// UnmarshalJSON 按 data 的首字符区分形态：'[' 走数组，'{' 走对象信封，其它
// 一律按不可解析处理（保留原失败口径，不做猜测）。
func (p *upstreamNewAPITokenPage) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '[':
		return json.Unmarshal(trimmed, &p.Items)
	case '{':
		var envelope struct {
			Items json.RawMessage `json:"items"`
			Total json.RawMessage `json:"total"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return err
		}
		// 键完全缺失（如 data:{} 或 {"records":[...],"total":5}）必须报错：
		// 静默当成 0 条令牌会让人以为「这站点没有令牌」，接着退回用户默认分组，
		// 可能用错分组的倍率，比解析失败更难查。
		if len(envelope.Items) == 0 {
			return fmt.Errorf("token list envelope has no items")
		}
		var items []upstreamNewAPITokenEntry
		if err := json.Unmarshal(envelope.Items, &items); err != nil {
			return err
		}
		p.Items = items
		// "items": null 是 Go 空切片序列化的正常结果，按空列表处理。
		if len(envelope.Total) > 0 {
			var total float64
			if err := json.Unmarshal(envelope.Total, &total); err == nil {
				p.Total = &total
			}
		}
		p.Enveloped = true
		return nil
	default:
		return fmt.Errorf("unexpected new-api token list data shape")
	}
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
	total := len(response.Data.Items)
	// 对象形态只认 data.total（实测顶层没有 total）；数组形态沿用顶层 total，
	// 缺省等于本页条数。
	totalValue := response.Data.Total
	if !response.Data.Enveloped {
		totalValue = response.Total
	}
	if value, ok := finiteUpstreamBalanceNumber(totalValue); ok && value >= 0 {
		total = int(value)
	}
	return response.Data.Items, total, nil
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

// upstreamNewAPITokenMatch 是一次令牌列表查找的结果。
type upstreamNewAPITokenMatch struct {
	// Names 是命中令牌声明的分组名。令牌的 group 可能是数组字面量字符串
	// （实测合聚 API），这里已拆成多个名字，调用方按逗号连接展示。
	Names []string
	// Total 是站点声明的令牌总数（缺省等于本页条数）。
	Total int
	// Matched 是命中条数：明文全等或掩码命中各算 1。
	Matched int
	// Status 是最后一次 /api/token/ 的 http 码，用于错误串。
	Status int
}

// fetchNewAPIUpstreamTokenGroup 按账号自己的推理 Key 在令牌列表里找到那条令牌，
// 返回它声明的一组分组名、列表总数与命中条数。total 大于本页条数时继续翻页
// （上限 upstreamNewAPITokenMaxPages 页）。http 码不含令牌，只用于错误串。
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
) (upstreamNewAPITokenMatch, error) {
	match := upstreamNewAPITokenMatch{}
	maskedHits := make([][]string, 0, 2)
	maskedCount := 0
	for page := 1; page <= upstreamNewAPITokenMaxPages; page++ {
		reply := s.fetchUpstreamMgmtEndpoint(ctx, account, proxyURL,
			upstreamNewAPITokensURL(baseURL, page, upstreamNewAPITokenPageSize),
			token, uid, upstreamNewAPITokenListMaxBodyBytes, now)
		match.Status = reply.status
		if reply.failure != "" || reply.status < 200 || reply.status >= 300 {
			return match, fmt.Errorf("new-api token list unavailable")
		}
		entries, total, err := parseUpstreamNewAPITokens(reply.body)
		if err != nil {
			return match, fmt.Errorf("new-api token list unparsable")
		}
		if total > match.Total {
			match.Total = total
		}
		for _, entry := range entries {
			if entry.Key == nil || entry.Group == nil {
				continue
			}
			names := parseUpstreamNewAPIGroupNames(*entry.Group)
			if len(names) == 0 {
				continue
			}
			if upstreamNewAPITokenKeyMatches(accountKey, *entry.Key) {
				match.Names = names
				match.Matched = maskedCount + 1
				return match, nil
			}
			if upstreamNewAPITokenKeyMaskMatches(accountKey, *entry.Key) {
				maskedCount++
				maskedHits = append(maskedHits, names)
			}
		}
		if len(entries) == 0 || total <= page*upstreamNewAPITokenPageSize {
			break
		}
	}
	match.Matched = maskedCount
	// 掩码只能确认「前 4 + 后 4」，必须唯一命中才敢认；多命中说明掩码在该站点不够
	// 区分，宁可退回兜底也不猜。
	if len(maskedHits) == 1 {
		match.Names = maskedHits[0]
	}
	return match, nil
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
	names := []string{}
	groupErr := ""
	lastStatus := 0
	// authHint 单独攒：管理接口鉴权失败（401/403）不是「分组表里没有这个分组」，
	// 它发生在读用户资料这一步，必须排到错误串最前面，不能被下游的
	// group ratio unavailable 盖住。
	authHint := ""
	noteAuthHint := func(status int, body []byte) {
		if authHint != "" {
			return
		}
		authHint = upstreamNewAPIMgmtAuthHint(status, body)
	}

	// ① 首选：按账号自己的推理 Key 精确匹配 /api/token/ 里那条令牌，拿它自己的
	// 分组。用户默认分组（/api/user/self）实测可能不在 groups 列表里（default），
	// 且同站点不同渠道的 Key 可能分属不同分组。
	accountKey := strings.TrimSpace(account.GetCredential("api_key"))
	if accountKey == "" {
		codes = append(codes, "tokens=no-key")
	} else {
		match, tokenErr := s.fetchNewAPIUpstreamTokenGroup(
			ctx, account, proxyURL, baseURL, token, uid, accountKey, now)
		lastStatus = match.Status
		if tokenErr != nil {
			// 列表本身没取到/没解析：matched/total 没有意义，只留 http 码。
			codes = append(codes, fmt.Sprintf("tokens=%d", match.Status))
			groupErr = "token list:" + tokenErr.Error()
		} else {
			// matched/total 让下一次失败时错误串自己说清是「没匹配上」还是
			// 「匹配上了但分组表里没有」，不必再靠查库猜。
			codes = append(codes, fmt.Sprintf("tokens=%d matched=%d total=%d",
				match.Status, match.Matched, match.Total))
			if len(match.Names) > 0 {
				names = match.Names
			}
		}
	}

	// ② 兜底：/api/user/self 的 data.group（该用户默认分组）。
	if len(names) == 0 {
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
				if selfNames := parseUpstreamNewAPIGroupNames(parsed); len(selfNames) > 0 {
					names = selfNames
				}
			} else if groupErr == "" {
				groupErr = "group:" + parseErr.Error()
			}
		} else {
			noteAuthHint(selfReply.status, selfReply.body)
			if groupErr == "" {
				groupErr = "user group unavailable"
			}
		}
	}

	if len(names) == 0 {
		if groupErr == "" {
			groupErr = "group:no usable group"
		}
		detail := redactUpstreamSecret(strings.Join(codes, " ")+" "+groupErr, token)
		if authHint != "" {
			detail = redactUpstreamSecret(authHint+"; "+detail, token)
		}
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
		noteAuthHint(groupsReply.status, groupsReply.body)
		detail := redactUpstreamSecret(strings.Join(codes, " "), token)
		if authHint != "" {
			detail = redactUpstreamSecret(authHint+"; "+detail, token)
		}
		return nil, detail, groupsReply.status,
			fmt.Errorf("new-api group ratios unavailable (%s)", detail)
	}
	ratio, ratios, descs, _, err := parseUpstreamNewAPIMgmtGroupRatios(groupsReply.body, names)
	if err != nil {
		detail := strings.Join(codes, " ") + " ratio:" + err.Error()
		if groupErr != "" {
			// 令牌列表/用户分组的失败最先发生，也最该被看见；不拼进来就会被
			// 下游的「分组不在列表里」完全盖住（0.2.39 的排障正是被带偏的）。
			// groupErr 为空时不留多余空格。
			detail += " " + groupErr
		}
		// 先脱敏再共用：返回值与错误串必须是同一份已脱敏文本。
		detail = redactUpstreamSecret(detail, token)
		return nil, detail, groupsReply.status,
			fmt.Errorf("new-api group ratios unavailable (%s)", detail)
	}

	// 与 Sub2API 契约同形：billing_scope=token、无高峰倍率，resolved/effective
	// 都等于分组 ratio。这样账户表的「上游声明倍率」与监控页的倍率列无需改前端
	// 就能显示这个数，采样器也会按 effective_rate_multiplier 落进 last_rate。
	// 令牌属于多个分组时取可用值的最大值（按最坏情况展示，避免低估成本）。
	// ratio 以原始浮点写入，不四舍五入。
	groupName := strings.Join(names, ",")
	data := map[string]any{
		"billing_scope":             "token",
		"group_rate_multiplier":     ratio,
		"resolved_rate_multiplier":  ratio,
		"effective_rate_multiplier": ratio,
		"peak_rate_enabled":         false,
		"ratio":                     ratio,
		"group_name":                groupName,
		"group_names":               names,
		"group_ratios":              ratios,
		"source":                    upstreamNewAPIRateSourceValue,
		"observed_at":               now.UTC().Format(time.RFC3339),
	}
	if len(descs) > 0 {
		data["group_description"] = descs[0]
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
