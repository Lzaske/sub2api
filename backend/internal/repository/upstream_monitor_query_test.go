package repository

import (
	"strings"
	"testing"
)

// TestUpstreamMonitorQueriesGroupBySite 守住站点合并的查询形状：
// 列表与合计都必须先按站点归组（DISTINCT ON group_key），否则同一站点多个
// 渠道的余额会被重复显示、重复累加。
func TestUpstreamMonitorQueriesGroupBySite(t *testing.T) {
	list := upstreamMonitorListQuery(upstreamMonitorOrder("name"), 0)
	for _, want := range []string{
		"CASE WHEN site = '' THEN 'account:'||id::text ELSE platform||':'||site END AS group_key",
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
		"CASE WHEN site = '' THEN 'account:'||id::text ELSE platform||':'||site END AS group_key",
		"DISTINCT ON (v.group_key)",
	} {
		if !strings.Contains(currency, want) {
			t.Fatalf("currency query missing %q", want)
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
