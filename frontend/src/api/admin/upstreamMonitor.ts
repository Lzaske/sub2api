/**
 * Admin Upstream Monitor API endpoints
 * 只读聚合/列表：数据来自已有的上游探测快照与本地汇总表；此文件只读现有数据，
 * 只有用户显式点击「立即读取」时才会经由探测接口触发一次真实上游探测。
 */

import { apiClient } from '../client'

// UpstreamBalanceStatus 是上游监控页显示的余额状态。
// exhausted = 探测成功且读到了明确的剩余金额，但金额 <= 0（用尽或欠费透支）；
// disabled = 该账号没有开启自动探测，压根没有余额可读（与 unknown「开了但没读到」
// 必须能分开：前者不需要排障，后者需要）。
export type UpstreamBalanceStatus = 'ok' | 'unlimited' | 'pending' | 'stale' | 'failed' | 'unsupported' | 'unknown' | 'exhausted' | 'disabled'

export type UpstreamSiteKind = 'sub2api' | 'newapi' | 'openai_compatible' | 'official' | 'custom'

export interface UpstreamMonitorAccount {
  account_id: number
  name: string
  notes?: string
  platform: string
  type: string
  status: string
  upstream_kind?: UpstreamSiteKind | string
  balance: number | null
  wallet_balance?: number | null
  wallet_status?: 'available' | 'forbidden' | 'unlimited' | string
  unit_assumed?: boolean
  unlimited: boolean
  unit: string
  balance_status: UpstreamBalanceStatus
  balance_read_at: string | null
  balance_fresh_until: string | null
  balance_error?: string
  // Site 是账号 base_url 的主机名。同一个 Site 的多个渠道共用一份站点余额，
  // 列表与合计都已按 Site 合并，SiteChannels 是这一行代表的渠道数，
  // Platforms 是组内出现过的平台（去重、升序）。
  site?: string
  site_channels?: number
  platforms?: string[]
  // Channels 是合并行展开后逐条渠道的明细（后端只在 site_channels > 1 时下发）。
  // 与 site_channels 同源同筛选，因此条数与箭头上的数字一致。
  channels?: UpstreamMonitorChannel[]
  rate: number | null
  rate_status?: string
  rate_synced?: number | null
  rate_read_at: string | null
  rate_error?: string
  rate_sync_enabled: boolean
  last_sampled_at?: string | null
  alert_threshold?: number | null
  alert_enabled?: boolean
  usage?: UpstreamUsageSummary | null
}

// UpstreamMonitorChannel 是合并行里的一条渠道明细：它自己的余额、自己的上游倍率、
// 自己的最近采样时间。顶层合并行只显示代表渠道的快照（不取平均、不相加）。
export interface UpstreamMonitorChannel {
  account_id: number
  name: string
  platform: string
  type: string
  status: string
  upstream_kind?: UpstreamSiteKind | string
  balance: number | null
  // 这个渠道背后的账户钱包余额。无限额度渠道的 balance 读不到，页面回退到这里。
  wallet_balance?: number | null
  unlimited: boolean
  unit: string
  balance_status: UpstreamBalanceStatus
  balance_read_at: string | null
  balance_error?: string
  rate: number | null
  rate_status?: string
  rate_read_at: string | null
  rate_error?: string
  last_sampled_at?: string | null
  alert_enabled?: boolean
}

export interface UpstreamUsageWindow {
  window: string
  limit: number
  used: number
  remaining: number
  remaining_pct: number
  reset_at?: string | null
}

export interface UpstreamUsageSummary {
  mode?: string
  key_status?: string
  plan_name?: string
  unit?: string
  unlimited?: boolean
  limit?: number | null
  used?: number | null
  remaining?: number | null
  min_remaining_pct?: number | null
  windows?: UpstreamUsageWindow[]
  expires_at?: string | null
  received_at?: string | null
  status?: string
}

export interface UpstreamCurrencyTotal {
  unit: string
  total: number
  accounts: number
}

export interface UpstreamSpendTotal {
  unit: string
  today: number
  last_7_days: number
  last_30_days: number
}

export interface UpstreamMonitorOverview {
  generated_at: string
  total_accounts: number
  with_balance: number
  healthy: number
  pending?: number
  stale: number
  failed: number
  unsupported: number
  /** exhausted = 探测成功且读到明确的剩余金额，但金额 <= 0（用尽或欠费透支）。 */
  exhausted?: number
  rate_known: number
  rate_changes_24h: number
  currencies: UpstreamCurrencyTotal[]
  attention: UpstreamMonitorAccount[]
  last_sample_at?: string | null
  spend: UpstreamSpendTotal[]
  open_alerts: number
}

export interface UpstreamMonitorPoint {
  balance: number
  unit: string
  sampled_at: string
}

export interface UpstreamTrendPoint {
  day: string
  unit: string
  spend: number
  balance_close?: number | null
  accounts: number
}

export interface UpstreamRateChange {
  id: number
  account_id: number
  name: string
  old_rate: number
  new_rate: number
  change_pct: number
  changed_at: string
}

export type UpstreamAlertKind =
  | 'balance_low'
  | 'balance_depleted'
  | 'rate_jump'
  | 'quota_low'
  | 'subscription_expiring'

export interface UpstreamAlert {
  id: number
  account_id: number
  name: string
  kind: UpstreamAlertKind
  level: 'warning' | 'critical' | string
  balance?: number | null
  threshold?: number | null
  unit: string
  old_rate?: number | null
  new_rate?: number | null
  message: string
  created_at: string
  acked_at?: string | null
}

export interface UpstreamAlertRule {
  account_id: number
  threshold: number
  unit: string
  rate_min_pct: number
  usage_min_pct: number
  expire_days: number
  enabled: boolean
  updated_at: string
}

export interface PageResult<T> {
  items: T[]
  total: number
  page: number
  page_size: number
  pages: number
}

export interface AccountQuery {
  page: number
  pageSize: number
  search?: string
  balanceStatus?: string
  platform?: string
  sort?: string
}

export interface RateQuery {
  page: number
  pageSize: number
  days?: number
  accountId?: number
  minPct?: number
}

export interface AlertQuery {
  page: number
  pageSize: number
  days?: number
  status?: string
  kind?: string
  accountId?: number
}

export async function getOverview(): Promise<UpstreamMonitorOverview> {
  const { data } = await apiClient.get<UpstreamMonitorOverview>('/admin/upstream-monitor/overview')
  return data
}

export async function listAccounts(query: AccountQuery): Promise<PageResult<UpstreamMonitorAccount>> {
  const { data } = await apiClient.get<PageResult<UpstreamMonitorAccount>>('/admin/upstream-monitor/accounts', {
    params: {
      page: query.page,
      page_size: query.pageSize,
      search: query.search || undefined,
      balance_status: query.balanceStatus || undefined,
      platform: query.platform || undefined,
      sort: query.sort || undefined,
    },
  })
  return data
}

export async function getHistory(accountId: number, days = 7): Promise<{ account_id: number; days: number; points: UpstreamMonitorPoint[] }> {
  const { data } = await apiClient.get<{ account_id: number; days: number; points: UpstreamMonitorPoint[] }>(
    `/admin/upstream-monitor/accounts/${accountId}/history`,
    { params: { days } }
  )
  return data
}

export async function getTrend(days = 7): Promise<{ days: number; points: UpstreamTrendPoint[] }> {
  const { data } = await apiClient.get<{ days: number; points: UpstreamTrendPoint[] }>('/admin/upstream-monitor/trend', {
    params: { days },
  })
  return data
}

export async function listRateChanges(query: RateQuery): Promise<PageResult<UpstreamRateChange>> {
  const { data } = await apiClient.get<PageResult<UpstreamRateChange>>('/admin/upstream-monitor/rate-changes', {
    params: {
      page: query.page,
      page_size: query.pageSize,
      days: query.days ?? 7,
      account_id: query.accountId || undefined,
      min_pct: query.minPct || undefined,
    },
  })
  return data
}

export async function listAlerts(query: AlertQuery): Promise<PageResult<UpstreamAlert>> {
  const { data } = await apiClient.get<PageResult<UpstreamAlert>>('/admin/upstream-monitor/alerts', {
    params: {
      page: query.page,
      page_size: query.pageSize,
      days: query.days ?? 7,
      status: query.status && query.status !== 'all' ? query.status : undefined,
      kind: query.kind || undefined,
      account_id: query.accountId || undefined,
    },
  })
  return data
}

export async function ackAlert(id: number): Promise<{ id: number; acked: boolean }> {
  const { data } = await apiClient.post<{ id: number; acked: boolean }>(`/admin/upstream-monitor/alerts/${id}/ack`)
  return data
}

export async function listAlertRules(): Promise<{ items: UpstreamAlertRule[] }> {
  const { data } = await apiClient.get<{ items: UpstreamAlertRule[] }>('/admin/upstream-monitor/alert-rules')
  return data
}

export async function saveAlertRule(rule: {
  account_id: number
  threshold: number
  unit: string
  rate_min_pct: number
  usage_min_pct: number
  expire_days: number
  enabled: boolean
}): Promise<UpstreamAlertRule> {
  const { data } = await apiClient.put<UpstreamAlertRule>('/admin/upstream-monitor/alert-rules', rule)
  return data
}

export async function deleteAlertRule(accountId: number): Promise<{ account_id: number; deleted: boolean }> {
  const { data } = await apiClient.delete<{ account_id: number; deleted: boolean }>(`/admin/upstream-monitor/alert-rules/${accountId}`)
  return data
}

export async function exportMonitorCsv(query: Omit<AccountQuery, 'page' | 'pageSize'>): Promise<Blob> {
  const { data } = await apiClient.get('/admin/upstream-monitor/export', {
    params: {
      search: query.search || undefined,
      balance_status: query.balanceStatus || undefined,
      platform: query.platform || undefined,
      sort: query.sort || undefined,
    },
    responseType: 'blob',
  })
  return data as Blob
}

export async function sampleNow(): Promise<{ scanned: number; sampled: number; rate_changes: number; alerts: number }> {
  const { data } = await apiClient.post<{ scanned: number; sampled: number; rate_changes: number; alerts: number }>(
    '/admin/upstream-monitor/sample'
  )
  return data
}

export const upstreamMonitorAPI = {
  getOverview,
  listAccounts,
  getHistory,
  getTrend,
  listRateChanges,
  listAlerts,
  ackAlert,
  listAlertRules,
  saveAlertRule,
  deleteAlertRule,
  exportMonitorCsv,
  sampleNow,
}

export default upstreamMonitorAPI
