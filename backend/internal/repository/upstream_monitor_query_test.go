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
func TestUpstreamMonitorUnlimitedHealthRanking(t *testing.T) {
	order := upstreamMonitorGroupPickOrder
	for _, want := range []string{
		"WHEN 'ok' THEN 0 WHEN 'unlimited' THEN 1 WHEN 'pending' THEN 2",
		"WHEN 'stale' THEN 3 WHEN 'unsupported' THEN 4 WHEN 'failed' THEN 5",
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
}
