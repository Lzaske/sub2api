package repository

import (
	"strings"
	"testing"
)

// siteOnlyGroupKey 是「一个站点一行」的唯一口径：同一个 base_url 下挂了
// openai / anthropic / grok 等多个平台也合成一行，平台不参与分组。
const siteOnlyGroupKey = "CASE WHEN site = '' THEN 'account:'||id::text ELSE site END AS group_key"

// TestUpstreamMonitorQueriesGroupBySite 守住站点合并的查询形状：
// 列表与合计都必须先按站点归组（DISTINCT ON group_key），否则同一站点多个
// 渠道的余额会被重复显示、重复累加。
func TestUpstreamMonitorQueriesGroupBySite(t *testing.T) {
	list := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 0)
	for _, want := range []string{
		siteOnlyGroupKey,
		"COUNT(*) OVER (PARTITION BY v.group_key)",
		"DISTINCT ON (v.group_key)",
		"v.site, v.site_channels",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("list query missing %q", want)
		}
	}

	currency := upstreamMonitorCurrencyQuery()
	for _, want := range []string{
		siteOnlyGroupKey,
		"DISTINCT ON (v.group_key)",
	} {
		if !strings.Contains(currency, want) {
			t.Fatalf("currency query missing %q", want)
		}
	}

	// 回归哨兵：平台（供应商）不得再参与归组。主人反馈同一站点下
	// openai + anthropic + grok 仍被拆成三行，正是这个维度造成的。
	for name, query := range map[string]string{"list": list, "currency": currency} {
		if strings.Contains(query, "platform||':'||site") {
			t.Fatalf("%s query still groups by platform and site", name)
		}
	}

	// 站点归组口径来自 base_url 的主机名：去掉协议与路径，保留端口。
	if !strings.Contains(list, "a.credentials->>'base_url'") {
		t.Fatal("list query does not derive site from credentials.base_url")
	}
	if !strings.Contains(currency, "credentials->>'base_url'") {
		t.Fatal("currency query does not derive site from credentials.base_url")
	}

	// 同一站点内先比新鲜窗口与采样时间，再按 id，避免只按 id 选到一个旧的快照。
	for _, want := range []string{
		"v.balance_fresh_until::timestamptz >= NOW()",
		"v.balance_received_at DESC NULLS LAST",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("list query missing %q", want)
		}
		if !strings.Contains(currency, want) {
			t.Fatalf("currency query missing %q", want)
		}
	}
}

// TestUpstreamMonitorListQueryReportsGroupPlatforms 守住合并行的 platforms 列：
// 组内平台必须去重、按字母升序汇总，前端据此显示「站点下有哪些供应商」。
func TestUpstreamMonitorListQueryReportsGroupPlatforms(t *testing.T) {
	list := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 0)
	for _, want := range []string{
		"array_agg(DISTINCT platform ORDER BY platform) AS platforms",
		"to_jsonb(g.platforms)::text",
		"LEFT JOIN grouped g ON g.group_key = v.group_key",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("list query missing %q", want)
		}
	}
}

// TestUpstreamMonitorListQueryReportsGroupChannels 守住合并行的逐渠道明细列：
// 明细必须与 counted 同源（同一个 valued + 同一个状态筛选），这样
// len(channels) == site_channels 恒成立，箭头上的数字与展开条数永远一致；
// 明细不带 searchID 优先级，按 account_id 升序稳定排序。
func TestUpstreamMonitorListQueryReportsGroupChannels(t *testing.T) {
	list := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 0)
	for _, want := range []string{
		"FROM counted c",
		"jsonb_agg(jsonb_build_object(",
		"ORDER BY c.id) AS channels",
		"to_jsonb(d.channels)::text",
		"LEFT JOIN detailed d ON d.group_key = v.group_key",
		// 逐渠道明细必须带钱包余额：无限额度渠道的 balance 读不到，页面靠
		// wallet_balance 回退，否则同一站点下只有代表渠道显示金额。
		"'wallet_balance_text', c.wallet_balance_text",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("list query missing %q", want)
		}
	}
	// 回归哨兵：新列只能追加在 platforms 之后，绝不能进共用常量
	// upstreamMonitorSelectColumns —— 那个常量被告警列表与导出查询共用，
	// 加进去会打崩另外两个扫描。
	if strings.Contains(upstreamMonitorSelectColumns, "channels") {
		t.Fatal("channels must not be added to the shared select columns constant")
	}
	// 明细 CTE 不得带搜索优先级（那是给代表行用的）。
	detailed := list[strings.Index(list, "), detailed AS ("):strings.Index(list, "), picked AS (")]
	if strings.Contains(detailed, "$6") {
		t.Fatal("the channel detail CTE must not carry the searchID priority")
	}
	// 明细必须走 counted（已应用状态筛选），不能直接读 valued。
	if strings.Contains(detailed, "FROM valued") {
		t.Fatal("the channel detail must be sourced from counted, not valued")
	}
}

// TestUpstreamMonitorChannelRowToService 守住明细 JSON → 强类型的还原口径：
// 数字与时间走与代表行相同的解析函数，缺值一律 nil / 零值，绝不写 0。
func TestUpstreamMonitorChannelRowToService(t *testing.T) {
	row := upstreamMonitorChannelRow{
		AccountID:         103,
		Name:              "zzone-GPTPRO",
		Platform:          "openai",
		Type:              "apikey",
		Status:            "active",
		UpstreamKind:      "newapi",
		BalanceText:       "7.9514",
		WalletBalanceText: "11.045114",
		UnlimitedText:     "false",
		Unit:              "USD",
		BalanceStatus:     "ok",
		BalanceReadAt:     "2026-12-09T09:34:54Z",
		RateText:          "0.11",
		RateStatus:        "ok",
		RateReadAt:        "2026-12-09T09:34:54Z",
		LastSampledAt:     "2026-12-09T09:34:54Z",
		AlertEnabled:      true,
	}
	channel := row.toService()
	if channel.AccountID != 103 || channel.Name != "zzone-GPTPRO" || channel.Platform != "openai" {
		t.Fatalf("identity fields were not carried over: %+v", channel)
	}
	if channel.Balance == nil || *channel.Balance != 7.9514 {
		t.Fatalf("balance was not parsed: %+v", channel.Balance)
	}
	if channel.WalletBalance == nil || *channel.WalletBalance != 11.045114 {
		t.Fatalf("wallet balance was not parsed: %+v", channel.WalletBalance)
	}
	if channel.Rate == nil || *channel.Rate != 0.11 {
		t.Fatalf("rate was not parsed: %+v", channel.Rate)
	}
	if channel.BalanceReadAt == nil || channel.RateReadAt == nil || channel.LastSampledAt == nil {
		t.Fatal("timestamps were not parsed")
	}
	if channel.Unlimited {
		t.Fatal("unlimited must follow the stored text, not default to true")
	}
	if !channel.AlertEnabled {
		t.Fatal("alert_enabled was not carried over")
	}

	// 读不到倍率：必须保持 nil（前端显示「—」），绝不写 0。
	missing := upstreamMonitorChannelRow{AccountID: 75, Name: "no-rate"}
	blank := missing.toService()
	if blank.Rate != nil {
		t.Fatalf("a missing ratio must stay nil, got %v", *blank.Rate)
	}
	if blank.Balance != nil {
		t.Fatalf("a missing balance must stay nil, got %v", *blank.Balance)
	}
	if blank.WalletBalance != nil {
		t.Fatalf("a missing wallet balance must stay nil, got %v", *blank.WalletBalance)
	}
	if blank.BalanceReadAt != nil || blank.RateReadAt != nil || blank.LastSampledAt != nil {
		t.Fatal("missing timestamps must stay nil")
	}
}

// TestUpstreamMonitorListQuerySearchPriority 守住「按 #id 搜索时搜中的渠道优先当
// 代表行」：只有 searchID > 0 才注入 $6 排序项，别的路径不能带上它。
func TestUpstreamMonitorListQuerySearchPriority(t *testing.T) {
	withID := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 7)
	if !strings.Contains(withID, "(v.id = $6::bigint) DESC") {
		t.Fatal("searching by #id must prefer the matching channel as the group representative")
	}
	withoutID := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 0)
	if strings.Contains(withoutID, "(v.id = $6::bigint) DESC") {
		t.Fatal("the search priority must only appear when searchID > 0")
	}
}

// TestUpstreamMonitorUnlimitedHealthRanking 守住「无限额度」的排位与合计口径：
// 无限额度套餐不是坏状态，健康度排在 ok 之后、pending 之前；它没有有限余额，
// 币种合计必须跳过它，免得把已用金额当成余额累加。
// exhausted（余额读到 <= 0）排在最前：它是「确认没钱了」这一最重要的事实。
func TestUpstreamMonitorUnlimitedHealthRanking(t *testing.T) {
	order := upstreamMonitorGroupPickOrder
	for _, want := range []string{
		"WHEN 'exhausted' THEN 0 WHEN 'ok' THEN 1 WHEN 'unlimited' THEN 2 WHEN 'pending' THEN 3",
		"WHEN 'stale' THEN 4 WHEN 'unknown' THEN 5 WHEN 'disabled' THEN 6",
		"WHEN 'unsupported' THEN 7 WHEN 'failed' THEN 8",
	} {
		if !strings.Contains(order, want) {
			t.Fatalf("group pick order missing %q", want)
		}
	}
	currency := upstreamMonitorCurrencyQuery()
	if !strings.Contains(currency, "'unlimited'") {
		t.Fatal("currency totals must skip unlimited rows")
	}
	if strings.Contains(currency, "'unsupported', 'pending')") {
		t.Fatal("currency totals still omit only the pre-unlimited statuses")
	}
	// 合计必须包含 exhausted（0 与负数是真实余额），排除 unknown / disabled
	// （它们没有可信数字）。只看 WHERE 门槛这一段：排序子句里本来就有
	// 'exhausted'（代表行优先级），不能拿整段查询去判断。
	currencyWhere := currency[strings.Index(currency, "WHERE v.effective_balance_num IS NOT NULL"):]
	currencyWhere = currencyWhere[:strings.Index(currencyWhere, "ORDER BY")]
	for _, want := range []string{"'unknown', 'disabled'"} {
		if !strings.Contains(currencyWhere, want) {
			t.Fatalf("currency totals must skip unknown/disabled rows, missing %q", want)
		}
	}
	if strings.Contains(currencyWhere, "'exhausted'") {
		t.Fatal("currency totals must not exclude exhausted rows: a depleted balance is a real reading")
	}
}

// TestUpstreamMonitorProbeDisabledStatus 守住「自动检测关闭」的账号落 disabled：
// 它既不是 unsupported（会让人去查上游），也不是 failed；余额数值照常带出，
// 手动「立即读取」的结果仍能看见。
func TestUpstreamMonitorProbeDisabledStatus(t *testing.T) {
	for name, cte := range map[string]string{
		"list":     upstreamMonitorListCTE,
		"overview": upstreamMonitorOverviewCTE,
	} {
		if !strings.Contains(cte, "THEN 'disabled'") {
			t.Fatalf("%s CTE does not map a disabled probe to the disabled status", name)
		}
		if !strings.Contains(cte, "upstream_billing_probe_enabled") {
			t.Fatalf("%s CTE does not read the probe-enabled flag", name)
		}
	}
	// 采样器读到的是同一份口径：disabled 的账号没有「当前余额」可采。
	snapshots := upstreamMonitorProbeSnapshotsQuery
	for _, want := range []string{
		"THEN 'disabled'",
		"upstream_billing_probe_enabled",
		// unknown / disabled 没有可信数字，金额必须置空，绝不能拿去采样。
		"'unknown', 'disabled'",
	} {
		if !strings.Contains(snapshots, want) {
			t.Fatalf("ListProbeSnapshots query missing %q", want)
		}
	}
	// exhausted 的余额是真实读数（0 或负数），必须照常带出。
	if strings.Contains(snapshots, "'exhausted'") {
		t.Fatal("ListProbeSnapshots must not exclude exhausted rows: a depleted balance is a real reading")
	}
}
