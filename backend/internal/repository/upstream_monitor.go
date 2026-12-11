package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upstreamMonitorRepository struct{ db *sql.DB }

// parsePositiveSearchID parses a positive int64 entity ID from a search keyword,
// accepting either bare digits ("12345") or a single leading hash ("#12345")
// with optional outer whitespace. Signs, inner spaces, zero, and non-digit text
// are rejected so only clean ID lookups trigger indexed PK predicates.
//
// The fork had this in its own search_id.go alongside ent-specific helpers; the
// baseline has no such file, so the parsing rule is kept here without the ent
// dependency the monitor never uses.
func parsePositiveSearchID(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	s = strings.TrimPrefix(s, "#")
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// NewUpstreamMonitorRepository builds the read model used by the operations
// center upstream monitor. It only reads accounts.extra and the two bounded
// history tables added by migration 307.
func NewUpstreamMonitorRepository(db *sql.DB) service.UpstreamMonitorRepository {
	return &upstreamMonitorRepository{db: db}
}

const upstreamMonitorListCTE = `
WITH src AS (
  SELECT a.id, a.name, COALESCE(a.notes,'') AS notes, a.platform, a.type, a.status,
         a.extra->'upstream_billing_probe' AS probe,
         a.extra->>'upstream_billing_rate_sync_enabled' AS rate_sync_text,
         COALESCE(a.extra->>'upstream_billing_probe_enabled','') AS probe_enabled_text,
         -- site 是账号 base_url 的主机名：同一站点的多个渠道共用同一份站点余额，
         -- 显示时要合并成一行。去掉协议与路径，保留端口（不同端口的部署是不同站点）。
         COALESCE(lower(regexp_replace(regexp_replace(btrim(COALESCE(a.credentials->>'base_url','')), '^[A-Za-z][A-Za-z0-9+.-]*://', ''), '[/?#].*$', '')), '') AS site
  FROM accounts a
  WHERE a.deleted_at IS NULL
    AND ($1 = '' OR a.platform = $1)
    AND ($2 = '' OR a.type = $2)
    AND ($3 = '' OR a.status = $3)
    AND ($4 = '' OR a.name ILIKE '%' || $4 || '%' OR COALESCE(a.notes,'') ILIKE '%' || $4 || '%' OR ($6::bigint > 0 AND a.id = $6::bigint))
), shaped AS (
  SELECT id, name, notes, platform, type, status, rate_sync_text, site, probe_enabled_text,
    NULLIF(probe->>'upstream_kind','') AS upstream_kind,
    NULLIF(probe->'balance'->'data'->>'remaining','') AS balance_text,
    NULLIF(probe->'balance'->'data'->>'wallet_balance','') AS wallet_balance_text,
    NULLIF(probe->'balance'->'data'->>'wallet_status','') AS wallet_status,
    NULLIF(probe->'balance'->'data'->>'unit_assumed','') AS unit_assumed_text,
    COALESCE(NULLIF(probe->'balance'->'data'->>'unit',''), NULLIF(probe->'balance'->'data'->>'wallet_unit','')) AS unit,
    NULLIF(probe->'balance'->'data'->>'unlimited','') AS unlimited_text,
    -- 自动检测关闭的账号没有「当前余额」可言：它既不是 unsupported（那会让人以为
    -- 上游不支持探测、去查上游），也不是 failed。统一落 disabled，页面直接说
    -- 「未启用探测」。余额数值照常带出，手动「立即读取」的结果仍能看见。
    CASE WHEN probe_enabled_text <> 'true' THEN 'disabled'
         ELSE NULLIF(probe->'balance'->>'status','') END AS balance_status,
    NULLIF(probe->'balance'->>'received_at','') AS balance_received_at,
    NULLIF(probe->'balance'->>'fresh_until','') AS balance_fresh_until,
    NULLIF(probe->'balance'->>'last_error','') AS balance_error,
    NULLIF(probe->'data'->>'effective_rate_multiplier','') AS rate_text,
    NULLIF(probe->>'status','') AS rate_status,
    NULLIF(probe->>'received_at','') AS rate_received_at,
    NULLIF(probe->>'last_error','') AS rate_error,
    NULLIF(probe->>'synced_rate_multiplier','') AS rate_synced_text,
    probe->'balance' AS balance_json
  FROM src
), valued AS (
  SELECT *,
    -- 同一站点归组，平台（供应商）不参与分组：主人明确要「一个站点一行」，
    -- 同一 base_url 下挂了 openai / anthropic / grok 等多个平台也合成一行，
    -- 组内平台另由 platforms 汇报。没有 base_url 的账号各自成组，用账号 id 兜底。
    CASE WHEN site = '' THEN 'account:'||id::text ELSE site END AS group_key,
    CASE WHEN balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN balance_text::numeric END AS balance_num,
    CASE WHEN wallet_balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN wallet_balance_text::numeric END AS wallet_balance_num,
    COALESCE(
      CASE WHEN balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN balance_text::numeric END,
      CASE WHEN wallet_balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN wallet_balance_text::numeric END
    ) AS effective_balance_num
  FROM shaped
)`

const upstreamMonitorOverviewCTE = `
WITH shaped AS (
  SELECT id, name, COALESCE(notes, '') AS notes, platform, type, status,
    -- 与列表 CTE 完全相同的站点归组口径，保证合计与列表一致。
    COALESCE(lower(regexp_replace(regexp_replace(btrim(COALESCE(credentials->>'base_url','')), '^[A-Za-z][A-Za-z0-9+.-]*://', ''), '[/?#].*$', '')), '') AS site,
    NULLIF(extra->'upstream_billing_probe'->>'upstream_kind','') AS upstream_kind,
    NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'remaining','') AS balance_text,
    NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'wallet_balance','') AS wallet_balance_text,
    NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'wallet_status','') AS wallet_status,
    NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'unit_assumed','') AS unit_assumed_text,
    COALESCE(NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'unit',''), NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'wallet_unit','')) AS unit,
    NULLIF(extra->'upstream_billing_probe'->'balance'->'data'->>'unlimited','') AS unlimited_text,
    COALESCE(extra->>'upstream_billing_probe_enabled','') AS probe_enabled_text,
    -- 与列表 CTE 完全相同的状态口径：自动检测关闭一律落 disabled。
    CASE WHEN COALESCE(extra->>'upstream_billing_probe_enabled','') <> 'true' THEN 'disabled'
         ELSE NULLIF(extra->'upstream_billing_probe'->'balance'->>'status','') END AS balance_status,
    NULLIF(extra->'upstream_billing_probe'->'balance'->>'received_at','') AS balance_received_at,
    NULLIF(extra->'upstream_billing_probe'->'balance'->>'fresh_until','') AS balance_fresh_until,
    NULLIF(extra->'upstream_billing_probe'->'balance'->>'last_error','') AS balance_error,
    NULLIF(extra->'upstream_billing_probe'->'data'->>'effective_rate_multiplier','') AS rate_text,
    NULLIF(extra->'upstream_billing_probe'->>'status','') AS rate_status,
    NULLIF(extra->'upstream_billing_probe'->>'received_at','') AS rate_received_at,
    NULLIF(extra->'upstream_billing_probe'->>'last_error','') AS rate_error,
    NULLIF(extra->'upstream_billing_probe'->>'synced_rate_multiplier','') AS rate_synced_text,
    extra->>'upstream_billing_rate_sync_enabled' AS rate_sync_text,
    extra->'upstream_billing_probe'->'balance' AS balance_json
  FROM accounts
  WHERE deleted_at IS NULL
), valued AS (
  SELECT *,
    -- 与列表 CTE 完全相同的站点归组口径（站点维度，不含平台），
    -- 保证顶部合计与列表行一一对应。
    CASE WHEN site = '' THEN 'account:'||id::text ELSE site END AS group_key,
    CASE WHEN balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN balance_text::numeric END AS balance_num,
    CASE WHEN wallet_balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN wallet_balance_text::numeric END AS wallet_balance_num,
    COALESCE(
      CASE WHEN balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN balance_text::numeric END,
      CASE WHEN wallet_balance_text ~ '^-?[0-9]+(\.[0-9]+)?$' THEN wallet_balance_text::numeric END
    ) AS effective_balance_num
  FROM shaped
)`

const upstreamMonitorSelectColumns = `
  v.id, v.name, v.notes, v.platform, v.type, v.status, v.upstream_kind,
  v.balance_text, v.wallet_balance_text, v.wallet_status, v.unit_assumed_text, v.unit, v.unlimited_text, v.balance_status, v.balance_received_at, v.balance_fresh_until, v.balance_error,
  v.rate_text, v.rate_status, v.rate_received_at, v.rate_error, v.rate_synced_text, v.rate_sync_text,
  st.last_sample_at, ar.threshold::float8, COALESCE(ar.enabled, false),
  v.balance_json::text`

// The status filter treats a fresh-window expiry as stale even though the
// stored status is still "ok", matching the value the UI displays.
const upstreamMonitorStatusFilter = ` AND (
  $5 = '' OR $5 = 'all'
  OR ($5 = 'stale' AND COALESCE(v.balance_status,'unknown') = 'stale')
  OR ($5 = 'stale' AND v.balance_status IN ('ok','unlimited','exhausted') AND v.balance_fresh_until IS NOT NULL AND v.balance_fresh_until::timestamptz < NOW())
  OR ($5 NOT IN ('','all','stale') AND COALESCE(v.balance_status,'unknown') = $5)
)`

func upstreamMonitorOrder(sort string) string {
	switch sort {
	case "balance_asc":
		return "v.effective_balance_num ASC NULLS LAST, v.name ASC, v.id ASC"
	case "balance_desc":
		return "v.effective_balance_num DESC NULLS LAST, v.name ASC, v.id ASC"
	default:
		return "v.name ASC, v.id ASC"
	}
}

// upstreamMonitorGroupPickOrder 决定同一站点有多个渠道时用哪一行代表该站点：
// 先按余额状态健康度（exhausted > ok > unlimited > pending > stale > unknown >
// disabled > unsupported > failed；无限额度套餐不是坏状态，exhausted 是「确认
// 没钱了」这一最重要的事实，必须排在最前面）；健康度相同则「新鲜窗口未过期」的
// 优先，再按采样时间新的优先；最后按账号 id 稳定排序。列表与币种合计共用这一份
// 排序，两次查询因此一定选中同一行。
const upstreamMonitorGroupPickOrder = `CASE COALESCE(v.balance_status,'unknown')
      WHEN 'exhausted' THEN 0 WHEN 'ok' THEN 1 WHEN 'unlimited' THEN 2 WHEN 'pending' THEN 3
      WHEN 'stale' THEN 4 WHEN 'unknown' THEN 5 WHEN 'disabled' THEN 6
      WHEN 'unsupported' THEN 7 WHEN 'failed' THEN 8 ELSE 9 END,
      CASE WHEN v.balance_fresh_until ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
             AND v.balance_fresh_until::timestamptz >= NOW() THEN 0 ELSE 1 END,
      v.balance_received_at DESC NULLS LAST, v.id ASC`

// upstreamMonitorListQuery 组装列表查询：先按状态筛选，再按站点归组统计渠道数
// （counted，统计的是符合当前筛选条件的渠道数），每组留一行代表（picked），
// 最后按页面排序、分页。searchID > 0 时（按 #id 搜索）让被搜中的渠道优先当
// 代表行，用户看到的就是他搜的那一条。
func upstreamMonitorListQuery(orderClause string, searchID int64) string {
	searchPriority := ""
	if searchID > 0 {
		searchPriority = "(v.id = $6::bigint) DESC, "
	}
	return upstreamMonitorListCTE + `
, counted AS (
  SELECT v.*, COUNT(*) OVER (PARTITION BY v.group_key) AS site_channels
  FROM valued v
  WHERE TRUE` + upstreamMonitorStatusFilter + `
), grouped AS (
  -- 同一站点可能挂了多个平台（供应商）的渠道，合并后要能看出组内有哪些平台。
  -- 只统计符合当前筛选条件的渠道，与 site_channels 的语义一致。
  SELECT group_key, array_agg(DISTINCT platform ORDER BY platform) AS platforms
  FROM counted
  GROUP BY group_key
), detailed AS (
  -- 逐渠道明细：与 counted 完全同源（同一个 valued + 同一个状态筛选），所以
  -- len(channels) 恒等于 site_channels，页面箭头上的数字与展开条数永远一致。
  -- 不带 searchID 优先级（那是给代表行用的），按 account_id 升序稳定排序。
  SELECT c.group_key,
    jsonb_agg(jsonb_build_object(
      'account_id', c.id,
      'name', c.name,
      'platform', c.platform,
      'type', c.type,
      'status', c.status,
      'upstream_kind', c.upstream_kind,
      'balance_text', c.balance_text,
      'wallet_balance_text', c.wallet_balance_text,
      'unlimited_text', c.unlimited_text,
      'unit', c.unit,
      'balance_status', c.balance_status,
      'balance_received_at', c.balance_received_at,
      'balance_error', c.balance_error,
      'rate_text', c.rate_text,
      'rate_status', c.rate_status,
      'rate_received_at', c.rate_received_at,
      'rate_error', c.rate_error,
      'last_sampled_at', st.last_sample_at,
      'alert_enabled', COALESCE(ar.enabled, false)
    ) ORDER BY c.id) AS channels
  FROM counted c
  LEFT JOIN upstream_monitor_state st ON st.account_id = c.id
  LEFT JOIN upstream_monitor_alert_rules ar ON ar.account_id = c.id
  GROUP BY c.group_key
), picked AS (
  SELECT DISTINCT ON (v.group_key) v.*
  FROM counted v
  ORDER BY v.group_key, ` + searchPriority + upstreamMonitorGroupPickOrder + `
)
SELECT` + upstreamMonitorSelectColumns + `,
  v.site, v.site_channels, to_jsonb(g.platforms)::text, to_jsonb(d.channels)::text
FROM picked v
LEFT JOIN grouped g ON g.group_key = v.group_key
LEFT JOIN detailed d ON d.group_key = v.group_key
LEFT JOIN upstream_monitor_state st ON st.account_id = v.id
LEFT JOIN upstream_monitor_alert_rules ar ON ar.account_id = v.id
ORDER BY ` + orderClause + `
LIMIT $7 OFFSET $8`
}

// upstreamMonitorCurrencyQuery 按站点去重后按币种合计：同一站点的多个渠道共用
// 一份余额，不能按渠道数重复累加。
func upstreamMonitorCurrencyQuery() string {
	return upstreamMonitorOverviewCTE + `
SELECT COALESCE(per_group.unit,''), SUM(per_group.balance)::float8, COUNT(*)
FROM (
  SELECT DISTINCT ON (v.group_key)
    COALESCE(v.unit,'') AS unit,
    v.effective_balance_num AS balance
  FROM valued v
  WHERE v.effective_balance_num IS NOT NULL
    -- exhausted 必须参与合计：0 与负数是真实读到的余额，把它排除掉会让顶部
    -- 合计在一个欠费站点上继续显示「还有钱」。unknown / disabled 没有可信数字，
    -- 它们本来就没有 effective_balance_num，但仍然显式列出以免以后放宽门槛。
    AND COALESCE(v.balance_status, '') NOT IN ('', 'failed', 'unsupported', 'pending', 'unlimited', 'unknown', 'disabled')
  ORDER BY v.group_key, ` + upstreamMonitorGroupPickOrder + `
) per_group
GROUP BY COALESCE(per_group.unit,'')
ORDER BY SUM(per_group.balance) DESC`
}

func (r *upstreamMonitorRepository) ListAccounts(ctx context.Context, filter service.UpstreamMonitorFilter) ([]service.UpstreamMonitorAccount, int64, error) {
	search := strings.TrimSpace(filter.Search)
	searchID, _ := parsePositiveSearchID(search)
	args := []any{filter.Platform, filter.AccountType, filter.AccountStatus, search, filter.BalanceStatus, searchID}
	var total int64
	// total 是分组后的行数：同一站点多个渠道算一行，与列表分页保持一致。
	if err := r.db.QueryRowContext(ctx, upstreamMonitorListCTE+`
SELECT COUNT(DISTINCT v.group_key) FROM valued v WHERE TRUE`+upstreamMonitorStatusFilter, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []service.UpstreamMonitorAccount{}, 0, nil
	}

	pageArgs := append(append([]any{}, args...), filter.PageSize, (filter.Page-1)*filter.PageSize)
	orderClause := upstreamMonitorOrder(filter.Sort)
	if searchID > 0 {
		orderClause = "(v.id = $6::bigint) DESC, " + orderClause
	}
	// 同一站点的多个渠道先合成一行（picked），再按页面排序、分页；
	// site_channels 报告这一行代表了多少个渠道。
	query := upstreamMonitorListQuery(orderClause, searchID)
	rows, err := r.db.QueryContext(ctx, query, pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]service.UpstreamMonitorAccount, 0, filter.PageSize)
	for rows.Next() {
		item, err := scanUpstreamMonitorAccountGrouped(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// scanUpstreamMonitorAccount 读取检测快照的公共列（详情、优先处理列表用）。
func scanUpstreamMonitorAccount(row scannable) (service.UpstreamMonitorAccount, error) {
	return scanUpstreamMonitorAccountRow(row)
}

// scanUpstreamMonitorAccountGrouped 读取列表查询在末尾多出的站点合并列：
// site 是归组用的主机名，site_channels 是这一行代表了多少个渠道，
// platforms 是组内出现过的平台（JSON 数组文本，去重升序），
// channels 是逐渠道明细（JSON 数组文本，按 account_id 升序）。
func scanUpstreamMonitorAccountGrouped(row scannable) (service.UpstreamMonitorAccount, error) {
	var site sql.NullString
	var siteChannels sql.NullInt64
	var platformsJSON sql.NullString
	var channelsJSON sql.NullString
	item, err := scanUpstreamMonitorAccountRow(row, &site, &siteChannels, &platformsJSON, &channelsJSON)
	if err != nil {
		return item, err
	}
	item.Site = site.String
	if siteChannels.Valid {
		item.SiteChannels = siteChannels.Int64
	}
	if platformsJSON.Valid && platformsJSON.String != "" {
		var platforms []string
		if err := json.Unmarshal([]byte(platformsJSON.String), &platforms); err == nil {
			item.Platforms = platforms
		}
	}
	// 只在合并行下发明细；单渠道行不带 channels 键，省流量。
	if item.SiteChannels > 1 && channelsJSON.Valid && channelsJSON.String != "" {
		var raw []upstreamMonitorChannelRow
		if err := json.Unmarshal([]byte(channelsJSON.String), &raw); err == nil {
			channels := make([]service.UpstreamMonitorChannel, 0, len(raw))
			for _, entry := range raw {
				channels = append(channels, entry.toService())
			}
			item.Channels = channels
		}
	}
	return item, nil
}

// upstreamMonitorChannelRow 是明细 CTE 输出的 JSON 形状：数字与时间都是文本，
// 与列表主查询的 shaped CTE 保持同一套文本口径，再由 toService 用与代表行相同
// 的解析函数还原成强类型，保证明细与顶部行读数一致。
type upstreamMonitorChannelRow struct {
	AccountID         int64  `json:"account_id"`
	Name              string `json:"name"`
	Platform          string `json:"platform"`
	Type              string `json:"type"`
	Status            string `json:"status"`
	UpstreamKind      string `json:"upstream_kind"`
	BalanceText       string `json:"balance_text"`
	WalletBalanceText string `json:"wallet_balance_text"`
	UnlimitedText     string `json:"unlimited_text"`
	Unit              string `json:"unit"`
	BalanceStatus     string `json:"balance_status"`
	BalanceReadAt     string `json:"balance_received_at"`
	BalanceError      string `json:"balance_error"`
	RateText          string `json:"rate_text"`
	RateStatus        string `json:"rate_status"`
	RateReadAt        string `json:"rate_received_at"`
	RateError         string `json:"rate_error"`
	LastSampledAt     string `json:"last_sampled_at"`
	AlertEnabled      bool   `json:"alert_enabled"`
}

func (r upstreamMonitorChannelRow) toService() service.UpstreamMonitorChannel {
	channel := service.UpstreamMonitorChannel{
		AccountID:     r.AccountID,
		Name:          r.Name,
		Platform:      r.Platform,
		Type:          r.Type,
		Status:        r.Status,
		UpstreamKind:  r.UpstreamKind,
		Unlimited:     r.UnlimitedText == "true",
		Unit:          r.Unit,
		BalanceStatus: r.BalanceStatus,
		BalanceError:  r.BalanceError,
		RateStatus:    r.RateStatus,
		RateError:     r.RateError,
		AlertEnabled:  r.AlertEnabled,
	}
	if value, ok := service.ParseUpstreamMonitorNumber(r.BalanceText); ok {
		channel.Balance = &value
	}
	// 钱包余额单独解析：无限额度渠道的 balance 读不到，页面回退到这里。
	if value, ok := service.ParseUpstreamMonitorNumber(r.WalletBalanceText); ok {
		channel.WalletBalance = &value
	}
	if value, ok := service.ParseUpstreamMonitorNumber(r.RateText); ok {
		channel.Rate = &value
	}
	channel.BalanceReadAt = service.ParseUpstreamSnapshotTime(r.BalanceReadAt)
	channel.RateReadAt = service.ParseUpstreamSnapshotTime(r.RateReadAt)
	channel.LastSampledAt = service.ParseUpstreamSnapshotTime(r.LastSampledAt)
	return channel
}

func scanUpstreamMonitorAccountRow(row scannable, extra ...any) (service.UpstreamMonitorAccount, error) {
	var item service.UpstreamMonitorAccount
	var notes, upstreamKind sql.NullString
	var balanceText, walletBalanceText, walletStatus, unitAssumedText, unit, unlimitedText, balanceStatus, balanceRead, balanceFresh, balanceErr sql.NullString
	var rateText, rateStatus, rateRead, rateErr, rateSynced, rateSync sql.NullString
	var lastSample sql.NullTime
	var alertThreshold sql.NullFloat64
	var alertEnabled bool
	var balanceJSON sql.NullString
	dest := []any{
		&item.AccountID, &item.Name, &notes, &item.Platform, &item.Type, &item.Status, &upstreamKind,
		&balanceText, &walletBalanceText, &walletStatus, &unitAssumedText, &unit, &unlimitedText, &balanceStatus, &balanceRead, &balanceFresh, &balanceErr,
		&rateText, &rateStatus, &rateRead, &rateErr, &rateSynced, &rateSync, &lastSample,
		&alertThreshold, &alertEnabled, &balanceJSON,
	}
	dest = append(dest, extra...)
	err := row.Scan(dest...)
	if err != nil {
		return item, err
	}
	if value, ok := service.ParseUpstreamMonitorNumber(balanceText.String); ok {
		item.Balance = &value
	}
	if value, ok := service.ParseUpstreamMonitorNumber(walletBalanceText.String); ok {
		item.WalletBalance = &value
	}
	item.UpstreamKind = upstreamKind.String
	item.WalletStatus = walletStatus.String
	item.UnitAssumed = unitAssumedText.String == "true"
	item.Notes = notes.String
	item.Unit = unit.String
	item.Unlimited = unlimitedText.String == "true"
	if balanceStatus.Valid {
		item.BalanceStatus = balanceStatus.String
	}
	item.BalanceReadAt = service.ParseUpstreamSnapshotTime(balanceRead.String)
	item.BalanceFreshTo = service.ParseUpstreamSnapshotTime(balanceFresh.String)
	item.BalanceError = balanceErr.String
	if value, ok := service.ParseUpstreamMonitorNumber(rateText.String); ok {
		item.Rate = &value
	}
	item.RateStatus = rateStatus.String
	item.RateError = rateErr.String
	if value, ok := service.ParseUpstreamMonitorNumber(rateSynced.String); ok {
		item.RateSynced = &value
	}
	item.RateSyncEnabled = rateSync.String == "true"
	item.RateReadAt = service.ParseUpstreamSnapshotTime(rateRead.String)
	if lastSample.Valid {
		value := lastSample.Time.UTC()
		item.LastSampledAt = &value
	}
	if alertThreshold.Valid {
		value := alertThreshold.Float64
		item.AlertThreshold = &value
	}
	item.AlertEnabled = alertEnabled
	item.Usage = service.ParseUpstreamUsageSummary(balanceJSON.String)
	return item, nil
}

func (r *upstreamMonitorRepository) Overview(ctx context.Context, now time.Time) (service.UpstreamMonitorOverview, error) {
	overview := service.UpstreamMonitorOverview{GeneratedAt: now}
	err := r.db.QueryRowContext(ctx, upstreamMonitorOverviewCTE+`
SELECT
  COUNT(*),
  COUNT(*) FILTER (WHERE v.effective_balance_num IS NOT NULL AND COALESCE(v.balance_status, '') NOT IN ('', 'failed', 'unsupported', 'pending', 'unknown', 'disabled')),
  COUNT(*) FILTER (WHERE COALESCE(v.balance_status,'') IN ('ok','unlimited') AND (v.balance_fresh_until IS NULL OR v.balance_fresh_until::timestamptz >= NOW())),
  COUNT(*) FILTER (WHERE v.balance_status = 'pending'),
  COUNT(*) FILTER (WHERE v.balance_status = 'failed'),
  COUNT(*) FILTER (WHERE v.balance_status = 'unsupported'),
  COUNT(*) FILTER (WHERE COALESCE(v.balance_status,'unknown') = 'stale' OR (v.balance_status IN ('ok','unlimited','exhausted') AND v.balance_fresh_until IS NOT NULL AND v.balance_fresh_until::timestamptz < NOW())),
  -- 余额为 0 / 为负是独立的一档：它不是 failed（探测成功了），也不是 healthy。
  -- 单独计数，页面才能一眼看出有几个账号已经没钱、并且可能已被自动停调。
  COUNT(*) FILTER (WHERE v.balance_status = 'exhausted' AND (v.balance_fresh_until IS NULL OR v.balance_fresh_until::timestamptz >= NOW())),
  COUNT(*) FILTER (WHERE v.rate_text IS NOT NULL)
FROM valued v`).Scan(
		&overview.TotalAccounts,
		&overview.WithBalance,
		&overview.Healthy,
		&overview.Pending,
		&overview.Failed,
		&overview.Unsupported,
		&overview.Stale,
		&overview.Exhausted,
		&overview.RateKnown,
	)
	if err != nil {
		return overview, err
	}

	// 合计按站点去重：同一站点的多个渠道共用一份余额，不能按渠道数重复累加。
	currencyRows, err := r.db.QueryContext(ctx, upstreamMonitorCurrencyQuery())
	if err != nil {
		return overview, err
	}
	defer func() { _ = currencyRows.Close() }()
	overview.Currencies = make([]service.UpstreamCurrencyTotal, 0, 4)
	for currencyRows.Next() {
		var total service.UpstreamCurrencyTotal
		if err := currencyRows.Scan(&total.Unit, &total.Total, &total.Accounts); err != nil {
			return overview, err
		}
		overview.Currencies = append(overview.Currencies, total)
	}
	if err := currencyRows.Err(); err != nil {
		return overview, err
	}

	attentionRows, err := r.db.QueryContext(ctx, upstreamMonitorOverviewCTE+`
SELECT`+upstreamMonitorSelectColumns+`
FROM valued v
LEFT JOIN upstream_monitor_state st ON st.account_id = v.id
LEFT JOIN upstream_monitor_alert_rules ar ON ar.account_id = v.id
WHERE v.balance_status IS NOT NULL AND (
    COALESCE(v.balance_status,'unknown') NOT IN ('pending','ok','unlimited','disabled')
    OR (v.balance_status IN ('ok','unlimited','exhausted') AND v.balance_fresh_until IS NOT NULL AND v.balance_fresh_until::timestamptz < NOW())
  )
ORDER BY CASE
    WHEN COALESCE(v.balance_status,'unknown') = 'exhausted' THEN 0
    WHEN COALESCE(v.balance_status,'unknown') = 'failed' THEN 1
    WHEN COALESCE(v.balance_status,'unknown') = 'unsupported' THEN 2
    WHEN COALESCE(v.balance_status,'unknown') = 'unknown' THEN 3
    WHEN COALESCE(v.balance_status,'unknown') = 'stale' THEN 4
    WHEN v.balance_status IN ('ok','unlimited','exhausted') AND v.balance_fresh_until IS NOT NULL AND v.balance_fresh_until::timestamptz < NOW() THEN 5
    ELSE 6 END,
  v.name ASC, v.id ASC
LIMIT 5`)
	if err != nil {
		return overview, err
	}
	defer func() { _ = attentionRows.Close() }()
	overview.Attention = make([]service.UpstreamMonitorAccount, 0, 5)
	for attentionRows.Next() {
		item, err := scanUpstreamMonitorAccount(attentionRows)
		if err != nil {
			return overview, err
		}
		overview.Attention = append(overview.Attention, item)
	}
	if err := attentionRows.Err(); err != nil {
		return overview, err
	}

	if err := r.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM upstream_rate_changes WHERE changed_at >= NOW() - INTERVAL '24 hours'`).Scan(&overview.RateChanges24h); err != nil {
		return overview, err
	}
	var lastSample sql.NullTime
	if err := r.db.QueryRowContext(ctx, `SELECT MAX(sampled_at) FROM upstream_balance_samples`).Scan(&lastSample); err != nil {
		return overview, err
	}
	if lastSample.Valid {
		value := lastSample.Time.UTC()
		overview.LastSampleAt = &value
	}
	return overview, nil
}

func (r *upstreamMonitorRepository) BalanceHistory(ctx context.Context, accountID int64, from time.Time) ([]service.UpstreamMonitorPoint, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT balance::float8, COALESCE(unit,''), sampled_at
FROM upstream_balance_samples
WHERE account_id = $1 AND sampled_at >= $2
ORDER BY sampled_at ASC
LIMIT 5000`, accountID, from)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	points := make([]service.UpstreamMonitorPoint, 0, 256)
	for rows.Next() {
		var point service.UpstreamMonitorPoint
		if err := rows.Scan(&point.Balance, &point.Unit, &point.SampledAt); err != nil {
			return nil, err
		}
		point.SampledAt = point.SampledAt.UTC()
		points = append(points, point)
	}
	return points, rows.Err()
}

func (r *upstreamMonitorRepository) RateChanges(ctx context.Context, filter service.UpstreamRateFilter) ([]service.UpstreamRateChange, int64, error) {
	var total int64
	if err := r.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM upstream_rate_changes
WHERE changed_at >= $1 AND ($2 = 0 OR account_id = $2)
  AND ($3::numeric = 0 OR (old_rate > 0 AND ABS((new_rate - old_rate) / old_rate) * 100 >= $3))`,
		filter.From, filter.AccountID, filter.MinPct).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []service.UpstreamRateChange{}, 0, nil
	}
	rows, err := r.db.QueryContext(ctx, `
SELECT c.id, c.account_id, COALESCE(a.name,''), c.old_rate::float8, c.new_rate::float8, c.changed_at
FROM upstream_rate_changes c
LEFT JOIN accounts a ON a.id = c.account_id
WHERE c.changed_at >= $1 AND ($2 = 0 OR c.account_id = $2)
  AND ($3::numeric = 0 OR (c.old_rate > 0 AND ABS((c.new_rate - c.old_rate) / c.old_rate) * 100 >= $3))
ORDER BY c.changed_at DESC, c.id DESC
LIMIT $4 OFFSET $5`,
		filter.From, filter.AccountID, filter.MinPct, filter.PageSize, (filter.Page-1)*filter.PageSize)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamRateChange, 0, filter.PageSize)
	for rows.Next() {
		var item service.UpstreamRateChange
		if err := rows.Scan(&item.ID, &item.AccountID, &item.Name, &item.OldRate, &item.NewRate, &item.ChangedAt); err != nil {
			return nil, 0, err
		}
		item.ChangePct = service.UpstreamRateChangePct(item.OldRate, item.NewRate)
		item.ChangedAt = item.ChangedAt.UTC()
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// upstreamMonitorProbeSnapshotsQuery 抽成常量，让口径可以被单测守住（见
// TestUpstreamMonitorProbeDisabledStatus），而不是内联在方法里改不动也测不到。
const upstreamMonitorProbeSnapshotsQuery = `
WITH src AS (
  SELECT a.id,
    CASE WHEN COALESCE(a.extra->>'upstream_billing_probe_enabled','') <> 'true' THEN 'disabled'
         ELSE COALESCE(NULLIF(a.extra->'upstream_billing_probe'->'balance'->>'status',''),'')
    END AS balance_status,
    NULLIF(a.extra->'upstream_billing_probe'->'balance'->'data'->>'remaining','') AS remaining_text,
    NULLIF(a.extra->'upstream_billing_probe'->'balance'->'data'->>'wallet_balance','') AS wallet_balance_text,
    COALESCE(NULLIF(a.extra->'upstream_billing_probe'->'balance'->'data'->>'unit',''), NULLIF(a.extra->'upstream_billing_probe'->'balance'->'data'->>'wallet_unit',''), '') AS unit,
    COALESCE(NULLIF(a.extra->'upstream_billing_probe'->'data'->>'effective_rate_multiplier',''),'') AS rate_text,
    COALESCE((a.extra->'upstream_billing_probe'->'balance')::text,'') AS balance_json,
    COALESCE(NULLIF(a.extra->'upstream_billing_probe'->'balance'->'data'->>'unlimited','') = 'true', false) AS unlimited
  FROM accounts a
  WHERE a.deleted_at IS NULL AND a.extra ? 'upstream_billing_probe'
)
SELECT s.id,
  s.balance_status,
  CASE WHEN s.balance_status NOT IN ('', 'failed', 'unsupported', 'pending', 'unknown', 'disabled')
    THEN COALESCE(s.remaining_text, s.wallet_balance_text, '')
    ELSE ''
  END,
  CASE WHEN s.balance_status NOT IN ('', 'failed', 'unsupported', 'pending', 'unknown', 'disabled')
    AND s.remaining_text IS NULL
    AND s.wallet_balance_text IS NOT NULL
    THEN 'wallet'
    ELSE ''
  END,
  s.unit,
  s.rate_text,
  s.balance_json,
  s.unlimited
FROM src s`

func (r *upstreamMonitorRepository) ListProbeSnapshots(ctx context.Context) ([]service.UpstreamProbeSnapshot, error) {
	// 状态口径与列表/合计完全一致：自动检测关闭一律落 disabled。它不是 failed，
	// 也没有「当前余额」可采，采样器据此跳过整行。
	//
	// 查询在 src 里把状态算一次，后面的金额 / 作用域门槛都引用同一个
	// s.balance_status，避免同一段 CASE 抄三遍后改漏一处。
	rows, err := r.db.QueryContext(ctx, upstreamMonitorProbeSnapshotsQuery)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamProbeSnapshot, 0, 256)
	for rows.Next() {
		var item service.UpstreamProbeSnapshot
		if err := rows.Scan(&item.AccountID, &item.BalanceStatus, &item.BalanceText, &item.BalanceScope, &item.Unit, &item.RateText, &item.BalanceJSON, &item.Unlimited); err != nil {
			return nil, err
		}
		item.Usage = service.ParseUpstreamUsageSummary(item.BalanceJSON)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *upstreamMonitorRepository) LoadSampleStates(ctx context.Context) (map[int64]service.UpstreamMonitorState, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT account_id, last_balance::float8, COALESCE(last_unit,''), last_rate::float8, last_sample_at
FROM upstream_monitor_state`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	states := make(map[int64]service.UpstreamMonitorState)
	for rows.Next() {
		var accountID int64
		var balance, rate sql.NullFloat64
		var unit string
		var lastSample sql.NullTime
		if err := rows.Scan(&accountID, &balance, &unit, &rate, &lastSample); err != nil {
			return nil, err
		}
		state := service.UpstreamMonitorState{LastUnit: unit}
		if balance.Valid {
			value := balance.Float64
			state.LastBalance = &value
		}
		if rate.Valid {
			value := rate.Float64
			state.LastRate = &value
		}
		if lastSample.Valid {
			value := lastSample.Time.UTC()
			state.LastSampleAt = &value
		}
		states[accountID] = state
	}
	return states, rows.Err()
}

func (r *upstreamMonitorRepository) ApplySamples(ctx context.Context, writes []service.UpstreamSampleWrite, pruneSamplesBefore, pruneRatesBefore, pruneDailyBefore time.Time) error {
	if len(writes) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, write := range writes {
		if write.SampledAt != nil {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO upstream_balance_samples(account_id, balance, unit, spend, sampled_at)
VALUES ($1, $2, $3, $4, $5)`, write.AccountID, write.Balance, write.Unit, write.Spend, *write.SampledAt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO upstream_monitor_daily(day, account_id, unit, spend, balance_close, updated_at)
VALUES ($1::date, $2, $3, $4, $5, NOW())
ON CONFLICT (day, account_id) DO UPDATE SET
  spend = upstream_monitor_daily.spend + EXCLUDED.spend,
  unit = EXCLUDED.unit,
  balance_close = EXCLUDED.balance_close,
  updated_at = NOW()`,
				service.UpstreamBeijingDay(*write.SampledAt),
				write.AccountID,
				write.Unit,
				write.Spend,
				write.Balance,
			); err != nil {
				return err
			}
		}
		var sampleArg any
		if write.SampledAt != nil {
			sampleArg = *write.SampledAt
		}
		stateUnit := write.BalanceStateUnit
		if stateUnit == "" {
			stateUnit = write.Unit
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO upstream_monitor_state(account_id, last_balance, last_unit, last_rate, last_sample_at, updated_at)
VALUES ($1, $2, $3, $4, $5, NOW())
ON CONFLICT (account_id) DO UPDATE SET
  last_balance = CASE WHEN $6 THEN EXCLUDED.last_balance ELSE upstream_monitor_state.last_balance END,
  last_unit = CASE WHEN $6 THEN EXCLUDED.last_unit ELSE upstream_monitor_state.last_unit END,
  last_rate = CASE WHEN $7 THEN EXCLUDED.last_rate ELSE upstream_monitor_state.last_rate END,
  last_sample_at = CASE WHEN $5 IS NOT NULL THEN EXCLUDED.last_sample_at ELSE upstream_monitor_state.last_sample_at END,
  updated_at = NOW()`,
			write.AccountID,
			nullableUpstreamFloat(write.HasBalance, write.Balance),
			stateUnit,
			nullableUpstreamFloat(write.HasRate, write.Rate),
			sampleArg,
			write.HasBalance,
			write.HasRate,
		); err != nil {
			return err
		}
		if write.RateChanged && write.PreviousRate != nil {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO upstream_rate_changes(account_id, old_rate, new_rate, source, changed_at)
VALUES ($1, $2, $3, 'probe', $4)`, write.AccountID, *write.PreviousRate, write.Rate, time.Now().UTC()); err != nil {
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM upstream_balance_samples WHERE sampled_at < $1`, pruneSamplesBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM upstream_rate_changes WHERE changed_at < $1`, pruneRatesBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM upstream_monitor_daily WHERE day < $1::date`, pruneDailyBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM upstream_monitor_alerts WHERE created_at < $1`, pruneRatesBefore); err != nil {
		return err
	}
	return tx.Commit()
}

func nullableUpstreamFloat(ok bool, value float64) any {
	if !ok {
		return nil
	}
	return value
}

func (r *upstreamMonitorRepository) SpendTotals(ctx context.Context, today time.Time) ([]service.UpstreamSpendTotal, error) {
	day := service.UpstreamBeijingDay(today)
	rows, err := r.db.QueryContext(ctx, `
SELECT unit,
  COALESCE(SUM(spend) FILTER (WHERE day = $1::date), 0)::float8,
  COALESCE(SUM(spend) FILTER (WHERE day >= $1::date - 6), 0)::float8,
  COALESCE(SUM(spend) FILTER (WHERE day >= $1::date - 29), 0)::float8
FROM upstream_monitor_daily
WHERE day >= $1::date - 29
GROUP BY unit
ORDER BY unit ASC`, day)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamSpendTotal, 0, 4)
	for rows.Next() {
		var item service.UpstreamSpendTotal
		if err := rows.Scan(&item.Unit, &item.Today, &item.Last7Days, &item.Last30Days); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *upstreamMonitorRepository) OpenAlertCount(ctx context.Context, since time.Time) (int64, error) {
	var total int64
	err := r.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM upstream_monitor_alerts
WHERE acked_at IS NULL AND created_at >= $1`, since).Scan(&total)
	return total, err
}

func (r *upstreamMonitorRepository) Trend(ctx context.Context, from time.Time) ([]service.UpstreamTrendPoint, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT to_char(day, 'YYYY-MM-DD'), unit,
  COALESCE(SUM(spend), 0)::float8,
  SUM(balance_close)::float8,
  COUNT(*) FILTER (WHERE balance_close IS NOT NULL)
FROM upstream_monitor_daily
WHERE day >= $1::date
GROUP BY day, unit
ORDER BY day ASC, unit ASC`, service.UpstreamBeijingDay(from))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamTrendPoint, 0, 64)
	for rows.Next() {
		var item service.UpstreamTrendPoint
		var balance sql.NullFloat64
		if err := rows.Scan(&item.Day, &item.Unit, &item.Spend, &balance, &item.Accounts); err != nil {
			return nil, err
		}
		if balance.Valid && item.Accounts > 0 {
			value := balance.Float64
			item.BalanceClose = &value
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *upstreamMonitorRepository) LoadAlertRules(ctx context.Context) (map[int64]service.UpstreamAlertRule, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT account_id, threshold::float8, COALESCE(unit,''), rate_min_pct::float8,
  usage_min_pct::float8, expire_days, enabled, updated_at
FROM upstream_monitor_alert_rules`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	rules := make(map[int64]service.UpstreamAlertRule)
	for rows.Next() {
		var rule service.UpstreamAlertRule
		if err := rows.Scan(&rule.AccountID, &rule.Threshold, &rule.Unit, &rule.RateMinPct,
			&rule.UsageMinPct, &rule.ExpireDays, &rule.Enabled, &rule.UpdatedAt); err != nil {
			return nil, err
		}
		rules[rule.AccountID] = rule
	}
	return rules, rows.Err()
}

func (r *upstreamMonitorRepository) UpsertAlertRule(ctx context.Context, rule service.UpstreamAlertRule) (service.UpstreamAlertRule, error) {
	err := r.db.QueryRowContext(ctx, `
INSERT INTO upstream_monitor_alert_rules(account_id, threshold, unit, rate_min_pct, usage_min_pct, expire_days, enabled, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
ON CONFLICT (account_id) DO UPDATE SET
  threshold = EXCLUDED.threshold,
  unit = EXCLUDED.unit,
  rate_min_pct = EXCLUDED.rate_min_pct,
  usage_min_pct = EXCLUDED.usage_min_pct,
  expire_days = EXCLUDED.expire_days,
  enabled = EXCLUDED.enabled,
  updated_at = NOW()
RETURNING account_id, threshold::float8, COALESCE(unit,''), rate_min_pct::float8,
  usage_min_pct::float8, expire_days, enabled, updated_at`,
		rule.AccountID, rule.Threshold, rule.Unit, rule.RateMinPct, rule.UsageMinPct, rule.ExpireDays, rule.Enabled,
	).Scan(&rule.AccountID, &rule.Threshold, &rule.Unit, &rule.RateMinPct,
		&rule.UsageMinPct, &rule.ExpireDays, &rule.Enabled, &rule.UpdatedAt)
	return rule, err
}

func (r *upstreamMonitorRepository) DeleteAlertRule(ctx context.Context, accountID int64) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM upstream_monitor_alert_rules WHERE account_id = $1`, accountID)
	return err
}

func (r *upstreamMonitorRepository) RecordAlerts(ctx context.Context, alerts []service.UpstreamAlert, cooldownSince time.Time) (int, error) {
	if len(alerts) == 0 {
		return 0, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	recorded := 0
	for _, alert := range alerts {
		result, err := tx.ExecContext(ctx, `
INSERT INTO upstream_monitor_alerts(account_id, kind, level, balance, threshold, unit, old_rate, new_rate, message, created_at)
SELECT $1::bigint, $2::varchar, $3, $4, $5, $6, $7, $8, $9, $10
WHERE NOT EXISTS (
  SELECT 1 FROM upstream_monitor_alerts
  WHERE account_id = $1::bigint AND kind = $2::varchar AND created_at >= $11::timestamptz
)`,
			alert.AccountID, alert.Kind, alert.Level,
			nullableUpstreamFloat(alert.Balance != nil, floatValue(alert.Balance)),
			nullableUpstreamFloat(alert.Threshold != nil, floatValue(alert.Threshold)),
			alert.Unit,
			nullableUpstreamFloat(alert.OldRate != nil, floatValue(alert.OldRate)),
			nullableUpstreamFloat(alert.NewRate != nil, floatValue(alert.NewRate)),
			alert.Message, alert.CreatedAt, cooldownSince,
		)
		if err != nil {
			return recorded, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return recorded, err
		}
		recorded += int(affected)
	}
	return recorded, tx.Commit()
}

func (r *upstreamMonitorRepository) Alerts(ctx context.Context, filter service.UpstreamAlertFilter) ([]service.UpstreamAlert, int64, error) {
	args := []any{filter.From, filter.AccountID, filter.Kind, filter.Acked}
	const where = `
WHERE al.created_at >= $1
  AND ($2 = 0 OR al.account_id = $2)
  AND ($3 = '' OR al.kind = $3)
  AND ($4 = '' OR ($4 = 'open' AND al.acked_at IS NULL) OR ($4 = 'acked' AND al.acked_at IS NOT NULL))`
	var total int64
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upstream_monitor_alerts al`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []service.UpstreamAlert{}, 0, nil
	}
	pageArgs := append(append([]any{}, args...), filter.PageSize, (filter.Page-1)*filter.PageSize)
	rows, err := r.db.QueryContext(ctx, `
SELECT al.id, al.account_id, COALESCE(a.name,''), al.kind, al.level,
  al.balance::float8, al.threshold::float8, COALESCE(al.unit,''),
  al.old_rate::float8, al.new_rate::float8, al.message, al.created_at, al.acked_at
FROM upstream_monitor_alerts al
LEFT JOIN accounts a ON a.id = al.account_id`+where+`
ORDER BY al.created_at DESC, al.id DESC
LIMIT $5 OFFSET $6`, pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamAlert, 0, filter.PageSize)
	for rows.Next() {
		var item service.UpstreamAlert
		var balance, threshold, oldRate, newRate sql.NullFloat64
		var acked sql.NullTime
		if err := rows.Scan(&item.ID, &item.AccountID, &item.Name, &item.Kind, &item.Level,
			&balance, &threshold, &item.Unit, &oldRate, &newRate, &item.Message, &item.CreatedAt, &acked); err != nil {
			return nil, 0, err
		}
		item.Balance = nullableUpstreamFloatPtr(balance)
		item.Threshold = nullableUpstreamFloatPtr(threshold)
		item.OldRate = nullableUpstreamFloatPtr(oldRate)
		item.NewRate = nullableUpstreamFloatPtr(newRate)
		item.CreatedAt = item.CreatedAt.UTC()
		if acked.Valid {
			value := acked.Time.UTC()
			item.AckedAt = &value
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (r *upstreamMonitorRepository) AckAlert(ctx context.Context, id int64) error {
	_, err := r.db.ExecContext(ctx, `
UPDATE upstream_monitor_alerts SET acked_at = NOW() WHERE id = $1 AND acked_at IS NULL`, id)
	return err
}

func (r *upstreamMonitorRepository) ListAccountsForExport(ctx context.Context, filter service.UpstreamMonitorFilter, limit int) ([]service.UpstreamMonitorAccount, error) {
	search := strings.TrimSpace(filter.Search)
	searchID, _ := parsePositiveSearchID(search)
	args := []any{filter.Platform, filter.AccountType, filter.AccountStatus, search, filter.BalanceStatus, searchID, limit}
	orderClause := upstreamMonitorOrder(filter.Sort)
	if searchID > 0 {
		orderClause = "(v.id = $6::bigint) DESC, " + orderClause
	}
	rows, err := r.db.QueryContext(ctx, upstreamMonitorListCTE+`
SELECT`+upstreamMonitorSelectColumns+`
FROM valued v
LEFT JOIN upstream_monitor_state st ON st.account_id = v.id
LEFT JOIN upstream_monitor_alert_rules ar ON ar.account_id = v.id
WHERE TRUE`+upstreamMonitorStatusFilter+`
ORDER BY `+orderClause+`
LIMIT $7`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]service.UpstreamMonitorAccount, 0, 64)
	for rows.Next() {
		item, err := scanUpstreamMonitorAccount(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func floatValue(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func nullableUpstreamFloatPtr(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	result := value.Float64
	return &result
}
