<template>
  <AppLayout>
    <div class="w-full min-w-0 space-y-6 pb-8">
      <header
        class="page-header mb-0 rounded-3xl bg-white p-5 shadow-sm ring-1 ring-gray-900/5 dark:bg-dark-800 dark:ring-dark-700 sm:p-6"
      >
        <div class="flex flex-wrap items-start justify-between gap-4">
          <div class="min-w-0">
            <h1 class="page-title flex items-center gap-2 text-xl font-black text-gray-900 dark:text-white">
              <span
                class="inline-flex h-8 w-8 items-center justify-center rounded-xl bg-blue-50 text-blue-500 dark:bg-blue-900/30 dark:text-blue-400"
              >
                <Icon name="chartBar" size="sm" />
              </span>
              {{ t('admin.upstreamMonitor.title') }}
            </h1>
            <p class="page-description mt-1.5 text-xs text-gray-500 dark:text-gray-400">
              {{ t('admin.upstreamMonitor.description') }}
            </p>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <button type="button" class="btn btn-secondary btn-sm" :disabled="exporting" @click="exportCsv">
              <Icon name="download" size="sm" />
              {{ text('导出 CSV', 'Export CSV') }}
            </button>
            <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="refresh">
              <Icon name="refresh" size="sm" :class="busy ? 'animate-spin' : ''" />
              {{ text('刷新', 'Refresh') }}
            </button>
            <button type="button" class="btn btn-primary btn-sm" :disabled="sampling" @click="pullSamples">
              <Icon name="check" size="sm" />
              {{ text('记录当前快照', 'Record current snapshots') }}
            </button>
          </div>
        </div>
      </header>

      <div
        v-if="error"
        class="flex items-start gap-2 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700 dark:border-red-900/50 dark:bg-red-950/30 dark:text-red-300"
        role="alert"
      >
        <Icon name="exclamationCircle" size="sm" class="mt-0.5 shrink-0" />
        <span class="min-w-0 break-words">{{ error }}</span>
      </div>

      <section class="grid gap-3 sm:grid-cols-2 xl:grid-cols-3" :aria-label="text('上游概览', 'Upstream overview')">
        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('上游总余额', 'Total upstream balance') }}</p>
          <div class="mt-2 space-y-1">
            <p
              v-for="currency in overview?.currencies ?? []"
              :key="currency.unit"
              class="text-2xl font-semibold tabular-nums text-gray-900 dark:text-white"
            >
              {{ formatMoney(currency.total, currency.unit) }}
            </p>
            <p v-if="!overview?.currencies?.length" class="text-2xl font-semibold text-gray-400 dark:text-dark-500">—</p>
          </div>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ overview?.with_balance ?? 0 }} / {{ overview?.total_accounts ?? 0 }}
            {{ text('个账号有余额', 'accounts with a balance') }}
          </p>
          <p class="mt-1 text-[11px] leading-snug text-gray-500 dark:text-dark-400">
            {{ tr('admin.upstreamMonitor.balanceNote', '仅统计有效余额快照（已排除读取失败/待重试账号）；New API 优先取 Key 剩余额度（Key 不限额时取账户钱包余额），同钱包多 Key 按账号分别统计', 'Includes valid balance snapshots only (failed and pending reads excluded); New API counts key remaining quota first and falls back to the account wallet balance when the key is unlimited, counted per account when keys share a wallet') }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('今日消费（估算）', 'Spend today (estimated)') }}</p>
          <div class="mt-2 space-y-1">
            <p v-for="item in overview?.spend ?? []" :key="item.unit" class="text-2xl font-semibold tabular-nums">
              {{ formatMoney(item.today, item.unit) }}
            </p>
            <p v-if="!overview?.spend?.length" class="text-2xl font-semibold text-gray-400 dark:text-dark-500">—</p>
          </div>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            <template v-for="(item, index) in overview?.spend ?? []" :key="`7d-${item.unit}`">
              <span v-if="index > 0"> · </span>{{ text('近 7 天', 'Last 7 days') }} {{ formatMoney(item.last_7_days, item.unit) }}
            </template>
            <span v-if="!overview?.spend?.length">{{ text('按余额下降推算，不含充值', 'Derived from balance drops, top-ups excluded') }}</span>
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('未处理告警', 'Open alerts') }}</p>
          <p
            class="mt-2 text-2xl font-semibold tabular-nums"
            :class="(overview?.open_alerts ?? 0) > 0 ? 'text-amber-600 dark:text-amber-400' : ''"
          >
            {{ overview?.open_alerts ?? 0 }}
          </p>
          <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ text('低余额、余额归零、倍率跳变', 'Low balance, depleted balance, rate jumps') }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('数据健康', 'Data health') }}</p>
          <p class="mt-2 text-2xl font-semibold tabular-nums">
            {{ overview?.healthy ?? 0 }}
            <span class="text-sm font-normal text-gray-500 dark:text-dark-400">/ {{ overview?.total_accounts ?? 0 }}</span>
          </p>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ text('过期', 'Stale') }} {{ overview?.stale ?? 0 }} · {{ text('失败', 'Failed') }} {{ overview?.failed ?? 0 }} ·
            {{ text('不支持', 'Unsupported') }} {{ overview?.unsupported ?? 0 }}<template v-if="(overview?.pending ?? 0) > 0">
              · {{ tr('admin.upstreamMonitor.pendingShort', '待重试', 'Pending') }} {{ overview?.pending }}</template>
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('倍率覆盖', 'Rate coverage') }}</p>
          <p class="mt-2 text-2xl font-semibold tabular-nums">{{ overview?.rate_known ?? 0 }}</p>
          <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ text('个账号已读到上游倍率', 'accounts have an upstream rate') }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ text('24 小时倍率变动', 'Rate changes in 24h') }}</p>
          <p
            class="mt-2 text-2xl font-semibold tabular-nums"
            :class="(overview?.rate_changes_24h ?? 0) > 0 ? 'text-amber-600 dark:text-amber-400' : ''"
          >
            {{ overview?.rate_changes_24h ?? 0 }}
          </p>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ text('最近采样', 'Last sample') }}
            {{ overview?.last_sample_at ? new Date(overview.last_sample_at).toLocaleString() : '—' }}
          </p>
        </article>
      </section>

      <section v-if="overview?.attention?.length" class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <h3 class="font-semibold text-gray-900 dark:text-white">{{ text('优先处理', 'Needs attention') }}</h3>
          <span class="text-xs text-gray-500 dark:text-dark-400">
            {{ text('按失败、不支持、过期排序', 'Ordered by failed, unsupported, stale') }}
          </span>
        </div>
        <div class="mt-3 flex flex-wrap gap-2">
          <button
            v-for="item in overview.attention"
            :key="item.account_id"
            type="button"
            class="inline-flex max-w-full items-center gap-2 rounded-full border border-gray-200 px-3 py-1 text-xs transition-colors hover:bg-gray-50 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary-500 dark:border-dark-700 dark:hover:bg-dark-700/50"
            @click="openDetail(item)"
          >
            <span class="truncate font-medium text-gray-900 dark:text-white">{{ item.name }}</span>
            <span v-if="item.upstream_kind" :class="kindBadgeClass(item.upstream_kind)">{{ kindLabel(item.upstream_kind) }}</span>
            <span :class="statusBadgeClass(item.balance_status)">{{ statusLabel(item.balance_status) }}</span>
            <span
              v-if="item.upstream_kind === 'newapi' && item.wallet_balance != null"
              class="tabular-nums text-gray-500 dark:text-dark-400"
            >{{ formatMoney(item.wallet_balance, item.unit) }}</span>
            <span v-else-if="item.unlimited" class="text-gray-500 dark:text-dark-400">{{ text('不限', 'Unlimited') }}</span>
            <span v-else-if="item.balance !== null" class="tabular-nums text-gray-500 dark:text-dark-400">
              {{ formatMoney(item.balance, item.unit) }}
            </span>
          </button>
        </div>
      </section>

      <section class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="font-semibold text-gray-900 dark:text-white">{{ text('余额与消费趋势', 'Balance and spend trend') }}</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('按北京时间按天汇总；余额取当天最后一次采样', 'Daily rollup on the Beijing calendar; balance is the last sample of the day') }}
            </p>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <Select
              v-if="trendUnits.length > 1"
              v-model="trendUnit"
              :options="trendUnitItems"
              class="w-32"
              :aria-label="text('币种', 'Currency')"
            />
            <div class="flex items-center gap-1 rounded-lg border border-gray-200 p-1 dark:border-dark-700">
              <button
                v-for="option in trendDayOptions"
                :key="option"
                type="button"
                class="btn btn-sm"
                :class="trendDays === option ? 'btn-primary' : 'btn-ghost'"
                @click="changeTrendDays(option)"
              >{{ option }}d</button>
            </div>
          </div>
        </div>

        <div v-if="trendChart" class="mt-3 overflow-x-auto">
          <svg
            :viewBox="`0 0 ${trendChart.width} ${trendChart.height}`"
            class="h-44 w-full min-w-[520px]"
            role="img"
            :aria-label="text('余额与消费趋势图', 'Balance and spend trend chart')"
          >
            <rect
              v-for="bar in trendChart.bars"
              :key="`bar-${bar.x}`"
              :x="bar.x"
              :y="bar.y"
              :width="bar.width"
              :height="bar.height"
              class="fill-amber-400/40"
            />
            <polyline :points="trendChart.line" fill="none" class="stroke-emerald-500" stroke-width="2" />
            <text
              v-for="label in trendChart.labels"
              v-show="label.show"
              :key="label.label + label.x"
              :x="label.x"
              :y="trendChart.height - 4"
              text-anchor="middle"
              class="fill-current text-[9px] text-gray-500 dark:text-dark-400"
            >{{ label.label }}</text>
          </svg>
          <div class="mt-2 flex flex-wrap items-center gap-4 text-xs text-gray-500 dark:text-dark-400">
            <span class="inline-flex items-center gap-1">
              <span class="inline-block h-0.5 w-4 bg-emerald-500" />{{ text('余额', 'Balance') }}
            </span>
            <span class="inline-flex items-center gap-1">
              <span class="inline-block h-2 w-3 rounded-sm bg-amber-400/60" />{{ text('当天消费', 'Spend') }}
            </span>
            <span class="tabular-nums">
              {{ text('余额峰值', 'Peak balance') }} {{ formatMoney(trendChart.maxBalance, trendUnit) }}
            </span>
          </div>
        </div>
        <p
          v-else
          class="mt-4 rounded-lg border border-dashed border-gray-300 p-6 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
        >
          {{ text('还没有汇总数据。点「记录当前快照」后，这里会按天累积。', 'No rollup yet. Record a snapshot and daily points start accumulating here.') }}
        </p>
      </section>

      <section class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="font-semibold text-gray-900 dark:text-white">{{ text('告警', 'Alerts') }}</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('低余额、额度不足、即将到期与倍率跳变，同账号同类型 6 小时内只记一条', 'Low balance, low quota, expiring plans and rate jumps; at most one entry per account and kind every 6 hours') }}
            </p>
          </div>
          <div class="flex items-center gap-2">
            <Select
              v-model="alertStatus"
              :options="alertStatusItems"
              class="w-32"
              :aria-label="text('告警状态', 'Alert status')"
            />
            <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ alertTotal }} {{ text('条', 'entries') }}
            </span>
          </div>
        </div>

        <div v-if="alerts.length" class="mt-3 divide-y divide-gray-200 dark:divide-dark-700">
          <div v-for="alert in alerts" :key="alert.id" class="flex flex-wrap items-start justify-between gap-2 py-2">
            <div class="min-w-0">
              <p class="flex flex-wrap items-center gap-2 text-sm">
                <span :class="alert.level === 'critical' ? 'badge badge-danger' : 'badge badge-warning'">
                  {{ alertKindLabel(alert.kind) }}
                </span>
                <span class="font-medium text-gray-900 dark:text-white">{{ alert.name || `#${alert.account_id}` }}</span>
                <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ new Date(alert.created_at).toLocaleString() }}
                </span>
              </p>
              <p class="mt-1 text-sm text-gray-500 dark:text-dark-400">{{ alert.message }}</p>
            </div>
            <div class="flex items-center gap-2">
              <span v-if="alert.acked_at" class="badge badge-gray">{{ text('已处理', 'Acked') }}</span>
              <button
                v-else
                type="button"
                class="btn btn-secondary btn-sm"
                @click="acknowledge(alert)"
              >
                <Icon name="check" size="sm" />
                {{ text('标记已处理', 'Ack') }}
              </button>
              <button type="button" class="btn btn-ghost btn-sm" @click="openAlertAccount(alert)">
                <Icon name="search" size="sm" />
                {{ text('处理', 'Open') }}
              </button>
            </div>
          </div>
        </div>
        <p
          v-else
          class="mt-3 rounded-lg border border-dashed border-gray-300 p-4 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
        >
          {{ text('当前筛选下没有告警', 'No alerts for this filter') }}
        </p>

        <div v-if="alertPages > 1" class="mt-3 flex items-center justify-end gap-2 text-xs text-gray-500 dark:text-dark-400">
          <button
            type="button"
            class="btn btn-ghost btn-sm btn-icon"
            :disabled="alertPage <= 1"
            :aria-label="text('上一页', 'Previous page')"
            @click="loadAlerts(alertPage - 1)"
          >
            <Icon name="chevronLeft" size="sm" />
          </button>
          <span class="tabular-nums">{{ alertPage }} / {{ alertPages }}</span>
          <button
            type="button"
            class="btn btn-ghost btn-sm btn-icon"
            :disabled="alertPage >= alertPages"
            :aria-label="text('下一页', 'Next page')"
            @click="loadAlerts(alertPage + 1)"
          >
            <Icon name="chevronRight" size="sm" />
          </button>
        </div>
      </section>

      <div class="flex flex-wrap items-center gap-3">
        <div class="w-full sm:max-w-64">
          <input
            v-model="search"
            type="text"
            class="input"
            :placeholder="text('搜索账号名称、备注或 ID', 'Search name, note, or ID')"
            :aria-label="text('搜索账号', 'Search accounts')"
          />
        </div>
        <Select
          v-model="statusFilter"
          :options="statusItems"
          class="w-40"
          :aria-label="text('余额状态', 'Balance status')"
        />
        <Select v-model="platformFilter" :options="platformItems" class="w-40" :aria-label="text('平台', 'Platform')" />
        <Select v-model="sort" :options="sortItems" class="w-40" :aria-label="text('排序', 'Sort')" />
      </div>

      <section class="card overflow-hidden">
        <DataTable :columns="columns" :data="rows" :loading="busy" row-key="account_id" :actions-count="3">
          <template #cell-account="{ row }">
            <div class="flex min-w-0 flex-wrap items-center gap-1.5 font-medium text-gray-900 dark:text-white">
              <span class="min-w-0 truncate">{{ row.name }}</span>
              <span v-if="row.upstream_kind" :class="['shrink-0', kindBadgeClass(row.upstream_kind)]">
                {{ kindLabel(row.upstream_kind) }}
              </span>
              <span
                v-if="row.alert_enabled"
                class="shrink-0 text-amber-500"
                :title="text('已设置余额告警', 'Balance alert enabled')"
              >
                <Icon name="bell" size="xs" />
              </span>
            </div>
            <p class="truncate text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ row.notes || `#${row.account_id} · ${row.platform} · ${row.type}` }}
            </p>
            <p v-if="row.notes" class="truncate text-xs tabular-nums text-gray-500 dark:text-dark-400">
              #{{ row.account_id }} · {{ row.platform }} · {{ row.type }}
            </p>
          </template>

          <template #cell-balance="{ row }">
            <template v-if="row.upstream_kind === 'newapi'">
              <div v-if="row.balance !== null" class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >{{ formatMoney(row.balance, row.unit) }}</span>
                  <span v-if="row.unit_assumed" class="badge badge-warning">
                    {{ tr('admin.upstreamMonitor.wallet.unitAssumedShort', '默认换算', 'Default ratio') }}
                  </span>
                </div>
                <p v-if="row.wallet_balance != null" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ tr('admin.upstreamMonitor.wallet.accountWallet', '账户余额', 'Account balance') }}
                  {{ formatMoney(row.wallet_balance, row.unit) }}
                </p>
                <p v-else-if="row.wallet_status === 'forbidden'" class="text-xs text-amber-600 dark:text-amber-400">
                  {{ tr('admin.upstreamMonitor.wallet.unauthorized', '账户余额未授权', 'Wallet unauthorized') }}
                </p>
              </div>
              <div v-else-if="row.wallet_balance != null" class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >{{ formatMoney(row.wallet_balance, row.unit) }}</span>
                  <span class="badge badge-primary">
                    {{ tr('admin.upstreamMonitor.wallet.badge', '账户钱包', 'Wallet') }}
                  </span>
                  <span v-if="row.unit_assumed" class="badge badge-warning">
                    {{ tr('admin.upstreamMonitor.wallet.unitAssumedShort', '默认换算', 'Default ratio') }}
                  </span>
                </div>
                <p v-if="row.unlimited" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ tr('admin.upstreamMonitor.wallet.keyUnlimited', 'Key 不限额', 'Key unlimited') }}
                </p>
              </div>
              <div v-else class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >{{ row.unlimited ? text('不限', 'Unlimited') : '—' }}</span>
                </div>
                <p v-if="row.wallet_status === 'forbidden'" class="text-xs text-amber-600 dark:text-amber-400">
                  {{ tr('admin.upstreamMonitor.wallet.unauthorized', '账户余额未授权', 'Wallet unauthorized') }}
                </p>
              </div>
            </template>
            <template v-else>
              <p
                class="font-medium tabular-nums"
                :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
              >
                {{ row.unlimited ? text('不限', 'Unlimited') : row.balance === null ? '—' : formatMoney(row.balance, row.unit) }}
              </p>
              <p
                v-if="row.wallet_balance != null && (row.balance === null || Math.abs(row.wallet_balance - row.balance) > 0.005)"
                class="text-xs tabular-nums text-gray-500 dark:text-dark-400"
              >
                {{ tr('admin.upstreamMonitor.wallet.accountWallet', '账户余额', 'Account balance') }}
                {{ formatMoney(row.wallet_balance, row.unit) }}
              </p>
            </template>
            <p class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ row.balance_read_at ? new Date(row.balance_read_at).toLocaleString() : text('尚未采集', 'Not sampled yet') }}
            </p>
          </template>

          <template #cell-status="{ row }">
            <span :class="statusBadgeClass(row.balance_status)">{{ statusLabel(row.balance_status) }}</span>
            <p v-if="row.alert_threshold != null" class="mt-1 text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ text('阈值', 'Threshold') }} {{ formatMoney(row.alert_threshold, row.unit) }}
            </p>
            <p v-if="row.balance_error" class="mt-1 max-w-xs whitespace-normal text-xs text-amber-600 dark:text-amber-400">
              {{ row.balance_error }}
            </p>
          </template>

          <template #cell-plan="{ row }">
            <div v-if="row.usage" class="space-y-0.5">
              <p class="truncate text-sm font-medium">{{ row.usage.plan_name || usageModeLabel(row.usage) }}</p>
              <p
                v-if="usageTightestLabel(row.usage)"
                class="text-xs tabular-nums"
                :class="usagePctClass(usageTightest(row.usage)?.remaining_pct ?? 100)"
              >
                {{ usageTightestLabel(row.usage) }}
              </p>
              <p v-if="row.usage.expires_at" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                {{ expiryLabel(row.usage.expires_at) }}
              </p>
            </div>
            <span v-else class="text-gray-500 dark:text-dark-400">—</span>
          </template>

          <template #cell-rate="{ row }">
            <p class="tabular-nums">{{ row.rate === null ? '—' : `× ${row.rate.toFixed(4)}` }}</p>
            <p class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ row.rate_sync_enabled ? text('同步已开启', 'Sync on') : text('仅观察', 'Observe only') }}
              <span v-if="row.rate_synced != null"> · {{ text('已写回', 'Applied') }} × {{ row.rate_synced.toFixed(4) }}</span>
            </p>
          </template>

          <template #cell-sampled="{ row }">
            <span class="tabular-nums">
              {{ row.last_sampled_at ? new Date(row.last_sampled_at).toLocaleString() : '—' }}
            </span>
          </template>

          <template #cell-actions="{ row }">
            <div class="flex items-center justify-end gap-1">
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                :aria-label="text('告警设置', 'Alert settings')"
                :title="text('告警设置', 'Alert settings')"
                @click="openDetail(row, true)"
              >
                <Icon name="bell" size="sm" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                :aria-label="text('详情', 'Details')"
                :title="text('详情', 'Details')"
                @click="openDetail(row)"
              >
                <Icon name="chartBar" size="sm" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                :aria-label="text('立即读取', 'Read now')"
                :title="text('立即读取', 'Read now')"
                :disabled="probingID !== null"
                @click="probeAccount(row)"
              >
                <Icon name="refresh" size="sm" :class="probingID === row.account_id ? 'animate-spin' : ''" />
              </button>
            </div>
          </template>

          <template #empty>
            <div class="mx-auto max-w-md space-y-1">
              <p class="font-medium text-gray-900 dark:text-white">
                {{ text('没有匹配的上游账号', 'No matching upstream accounts') }}
              </p>
              <p class="text-sm text-gray-500 dark:text-dark-400">
                {{ text('先在账号管理里为 API Key 账号开启上游余额探测；这里只读取已采集的结果。', 'Enable the upstream balance probe for API-key accounts first; this page only reads stored results.') }}
              </p>
            </div>
          </template>
        </DataTable>

        <div v-if="total > 0" class="border-t border-gray-100 px-4 py-3 dark:border-dark-700">
          <Pagination
            :page="page"
            :total="total"
            :page-size="pageSize"
            @update:page="goPage"
            @update:pageSize="handlePageSizeChange"
          />
        </div>
      </section>

      <section class="card p-4">
        <button
          type="button"
          class="flex w-full items-center justify-between rounded-md text-left focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary-500"
          @click="rateOpen = !rateOpen"
        >
          <span class="font-semibold text-gray-900 dark:text-white">{{ text('倍率变动记录', 'Rate change history') }}</span>
          <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ text('最近 7 天 · 共', 'Last 7 days ·') }} {{ rateTotal }} {{ text('条', 'entries') }}
          </span>
        </button>
        <div v-if="rateOpen" class="mt-3 space-y-3">
          <div class="flex flex-wrap items-center gap-2">
            <Select
              v-model="rateMinPct"
              :options="rateMinPctItems"
              class="w-40"
              :aria-label="text('最小变动幅度', 'Minimum move')"
            />
            <span class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('只显示幅度不小于该值的变动', 'Only moves at least this large') }}
            </span>
          </div>
          <div class="table-container">
            <table class="table">
              <thead>
                <tr>
                  <th>{{ text('账号', 'Account') }}</th>
                  <th>{{ text('原倍率', 'Previous') }}</th>
                  <th>{{ text('新倍率', 'New') }}</th>
                  <th>{{ text('幅度', 'Move') }}</th>
                  <th>{{ text('时间', 'When') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="change in rateChanges" :key="change.id">
                  <td>
                    {{ change.name || `#${change.account_id}` }}
                    <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">#{{ change.account_id }}</span>
                  </td>
                  <td class="tabular-nums">× {{ change.old_rate.toFixed(4) }}</td>
                  <td
                    class="tabular-nums"
                    :class="change.new_rate > change.old_rate ? 'text-amber-600 dark:text-amber-400' : 'text-emerald-600 dark:text-emerald-400'"
                  >× {{ change.new_rate.toFixed(4) }}</td>
                  <td
                    class="tabular-nums"
                    :class="change.change_pct > 0 ? 'text-amber-600 dark:text-amber-400' : 'text-emerald-600 dark:text-emerald-400'"
                  >{{ formatPct(change.change_pct) }}</td>
                  <td class="tabular-nums">{{ new Date(change.changed_at).toLocaleString() }}</td>
                </tr>
                <tr v-if="!rateChanges.length">
                  <td colspan="5" class="py-3 text-center text-gray-500 dark:text-dark-400">
                    {{ text('没有符合条件的倍率变动', 'No rate changes match this filter') }}
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <div v-if="ratePages > 1" class="flex items-center justify-end gap-2 text-xs text-gray-500 dark:text-dark-400">
            <button
              type="button"
              class="btn btn-ghost btn-sm btn-icon"
              :disabled="ratePage <= 1"
              :aria-label="text('上一页', 'Previous page')"
              @click="loadRateChanges(ratePage - 1)"
            >
              <Icon name="chevronLeft" size="sm" />
            </button>
            <span class="tabular-nums">{{ ratePage }} / {{ ratePages }}</span>
            <button
              type="button"
              class="btn btn-ghost btn-sm btn-icon"
              :disabled="ratePage >= ratePages"
              :aria-label="text('下一页', 'Next page')"
              @click="loadRateChanges(ratePage + 1)"
            >
              <Icon name="chevronRight" size="sm" />
            </button>
          </div>
        </div>
      </section>
    </div>

    <BaseDialog
      :show="detailOpen"
      :title="selected ? `${selected.name} · #${selected.account_id}` : ''"
      @close="closeDetail"
    >
      <div v-if="selected" class="space-y-4">
        <div class="grid grid-cols-1 gap-3 text-sm sm:grid-cols-2">
          <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
            <p class="text-xs text-gray-500 dark:text-dark-400">
              {{ selected.upstream_kind === 'newapi' && selected.balance === null && selected.wallet_balance != null ? tr('admin.upstreamMonitor.wallet.accountWallet', '账户余额', 'Account balance') : text('当前余额', 'Current balance') }}
            </p>
            <p class="mt-1 text-xl font-semibold tabular-nums text-gray-900 dark:text-white">
              <template v-if="selected.upstream_kind === 'newapi' && selected.balance === null && selected.wallet_balance != null">
                {{ formatMoney(selected.wallet_balance, selected.unit) }}
              </template>
              <template v-else>
                {{ selected.unlimited ? text('不限', 'Unlimited') : selected.balance === null ? '—' : formatMoney(selected.balance, selected.unit) }}
              </template>
            </p>
            <p v-if="selected.upstream_kind === 'newapi'" class="mt-1 text-xs tabular-nums text-gray-500 dark:text-dark-400">
              <template v-if="selected.balance !== null && selected.wallet_balance != null">
                {{ tr('admin.upstreamMonitor.wallet.accountWallet', '账户余额', 'Account balance') }}：{{ formatMoney(selected.wallet_balance, selected.unit) }}
              </template>
              <template v-else>
                {{ tr('admin.upstreamMonitor.wallet.keyQuota', 'Key 额度', 'Key quota') }}：{{ selected.unlimited ? tr('admin.upstreamMonitor.wallet.unlimited', '不限', 'Unlimited') : selected.balance === null ? '—' : formatMoney(selected.balance, selected.unit) }}
              </template>
              <template v-if="selected.wallet_balance == null && selected.wallet_status === 'forbidden'">
                · {{ tr('admin.upstreamMonitor.wallet.unauthorized', '账户余额未授权', 'Wallet unauthorized') }}
              </template>
            </p>
            <p v-if="selected.unit_assumed" class="mt-1 text-[11px] text-amber-600 dark:text-amber-400">
              {{ tr('admin.upstreamMonitor.wallet.unitAssumedNote', '按 New API 默认比例（500,000 点 = $1）换算；若上游修改比例或币种，金额仅供参考。', 'Converted at New API default ratio (500,000 points = $1); if the upstream changed its ratio or display currency, amounts are approximate.') }}
            </p>
            <span class="mt-2 inline-flex" :class="statusBadgeClass(selected.balance_status)">
              {{ statusLabel(selected.balance_status) }}
            </span>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
            <p class="text-xs text-gray-500 dark:text-dark-400">{{ text('上游倍率', 'Upstream rate') }}</p>
            <p class="mt-1 text-xl font-semibold tabular-nums text-gray-900 dark:text-white">
              {{ selected.rate === null ? '—' : `× ${selected.rate.toFixed(4)}` }}
            </p>
            <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
              {{ selected.rate_sync_enabled ? text('已开启倍率同步', 'Rate sync enabled') : text('仅观察，不写回', 'Observe only') }}
            </p>
          </div>
        </div>

        <section v-if="selected.usage" class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h4 class="text-sm font-semibold text-gray-900 dark:text-white">{{ text('套餐与额度', 'Plan and quota') }}</h4>
            <span v-if="selected.usage.key_status" class="badge badge-gray">{{ selected.usage.key_status }}</span>
          </div>
          <dl class="mt-2 grid grid-cols-2 gap-2 text-sm">
            <div>
              <dt class="text-xs text-gray-500 dark:text-dark-400">{{ text('套餐', 'Plan') }}</dt>
              <dd>{{ selected.usage.plan_name || usageModeLabel(selected.usage) }}</dd>
            </div>
            <div>
              <dt class="text-xs text-gray-500 dark:text-dark-400">{{ text('到期时间', 'Expires') }}</dt>
              <dd class="tabular-nums">
                {{ selected.usage.expires_at ? new Date(selected.usage.expires_at).toLocaleString() : '—' }}
              </dd>
            </div>
          </dl>
          <div v-if="selected.usage.windows?.length" class="mt-3 space-y-2">
            <div v-for="window in selected.usage.windows" :key="window.window">
              <div class="flex flex-wrap items-center justify-between gap-1 text-xs">
                <span class="text-gray-500 dark:text-dark-400">{{ usageWindowLabel(window.window) }}</span>
                <span class="tabular-nums">
                  {{ formatMoney(window.used, selected.usage.unit) }} / {{ formatMoney(window.limit, selected.usage.unit) }} ·
                  {{ window.remaining_pct.toFixed(1) }}%
                </span>
              </div>
              <div class="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-gray-100 dark:bg-dark-700">
                <div
                  class="h-full rounded-full"
                  :class="usageBarClass(window.remaining_pct)"
                  :style="{ width: `${Math.max(0, Math.min(100, window.remaining_pct))}%` }"
                />
              </div>
              <p v-if="window.reset_at" class="mt-0.5 text-[11px] tabular-nums text-gray-500 dark:text-dark-400">
                {{ text('下次重置', 'Resets') }} {{ new Date(window.reset_at).toLocaleString() }}
              </p>
            </div>
          </div>
          <p v-else-if="selected.usage.limit != null" class="mt-2 text-sm tabular-nums">
            {{ text('密钥额度', 'Key quota') }}：{{ formatMoney(selected.usage.used ?? 0, selected.usage.unit) }} /
            {{ formatMoney(selected.usage.limit, selected.usage.unit) }}
            <span v-if="selected.usage.min_remaining_pct != null" class="text-gray-500 dark:text-dark-400">
              · {{ text('剩余', 'Remaining') }} {{ selected.usage.min_remaining_pct.toFixed(1) }}%
            </span>
          </p>
          <p v-else class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ text('上游没有返回额度窗口；余额模式账号只有钱包余额。', 'The upstream reported no quota window; wallet accounts only carry a balance.') }}
          </p>
        </section>

        <dl class="grid grid-cols-1 gap-2 text-sm sm:grid-cols-3">
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">{{ text('平台', 'Platform') }}</dt>
            <dd>{{ selected.platform }} · {{ selected.type }}</dd>
          </div>
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">
              {{ tr('admin.upstreamMonitor.siteKind.label', '站点类型', 'Site type') }}
            </dt>
            <dd class="mt-0.5">
              <span v-if="selected.upstream_kind" :class="kindBadgeClass(selected.upstream_kind)">
                {{ kindLabel(selected.upstream_kind) }}
              </span>
              <span v-else class="text-gray-500 dark:text-dark-400">—</span>
            </dd>
          </div>
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">{{ text('账号状态', 'Account status') }}</dt>
            <dd>{{ selected.status }}</dd>
          </div>
        </dl>

        <p
          v-if="selected.balance_error"
          class="rounded-lg bg-amber-50 p-3 text-sm text-amber-800 dark:bg-amber-950/30 dark:text-amber-300"
        >
          {{ selected.balance_error }}
        </p>

        <section class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
          <div class="flex items-center justify-between">
            <h4 class="text-sm font-semibold text-gray-900 dark:text-white">
              {{ text('余额 / 倍率告警', 'Balance and rate alerts') }}
            </h4>
            <span v-if="selected.alert_enabled" class="badge badge-warning">{{ text('已开启', 'Enabled') }}</span>
          </div>
          <div class="mt-3 grid gap-3 sm:grid-cols-3">
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('余额阈值', 'Balance threshold') }}
              <input v-model.number="ruleForm.threshold" type="number" min="0" step="0.01" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('币种', 'Currency') }}
              <input v-model="ruleForm.unit" type="text" class="input mt-1 w-full" :placeholder="selected.unit || 'USD'" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('倍率提醒幅度 %', 'Rate alert move %') }}
              <input v-model.number="ruleForm.rate_min_pct" type="number" min="0" max="100" step="1" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('额度剩余提醒 %', 'Quota remaining %') }}
              <input v-model.number="ruleForm.usage_min_pct" type="number" min="0" max="100" step="1" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ text('到期提前提醒（天）', 'Expiry lead (days)') }}
              <input v-model.number="ruleForm.expire_days" type="number" min="0" max="365" step="1" class="input mt-1 w-full" />
            </label>
          </div>
          <div class="mt-3 flex flex-wrap items-center justify-between gap-2">
            <label class="inline-flex items-center gap-2 text-sm">
              <Toggle v-model="ruleForm.enabled" />
              <span>{{ text('启用告警', 'Enable alerts') }}</span>
            </label>
            <div class="flex items-center gap-2">
              <button
                v-if="rulesByAccount[selected.account_id]"
                type="button"
                class="btn btn-danger btn-sm"
                @click="removeRule"
              >
                {{ text('删除规则', 'Delete rule') }}
              </button>
              <button type="button" class="btn btn-primary btn-sm" :disabled="savingRule" @click="saveRule">
                {{ text('保存规则', 'Save rule') }}
              </button>
            </div>
          </div>
          <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ text('阈值为 0 且启用时只提醒余额归零；留空币种表示不限制币种。额度与到期提醒读的是上游 /v1/usage 已返回的套餐窗口；填 0 表示沿用默认值（额度 20%、到期提前 7 天）。', 'With a zero threshold only a depleted balance alerts; an empty currency matches any unit. Quota and expiry alerts read the plan windows the upstream already returned from /v1/usage; 0 keeps the default (20% quota, 7-day expiry lead).') }}
          </p>
        </section>

        <div>
          <div class="mb-2 flex items-center justify-between">
            <p class="text-sm font-medium">{{ text('余额历史', 'Balance history') }}</p>
            <div class="flex items-center gap-1">
              <button
                v-for="days in [7, 14, 30]"
                :key="`h-${days}`"
                type="button"
                class="btn btn-sm"
                :class="historyDays === days ? 'btn-primary' : 'btn-ghost'"
                @click="loadHistory(days)"
              >{{ days }}d</button>
            </div>
          </div>
          <svg v-if="chart" viewBox="0 0 600 120" class="h-32 w-full" role="img" :aria-label="text('余额历史曲线', 'Balance history chart')">
            <polyline :points="chart.polyline" fill="none" class="stroke-emerald-500" stroke-width="2" />
          </svg>
          <p
            v-else
            class="rounded-lg border border-dashed border-gray-300 p-3 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
          >
            {{ text('这个账号还没有足够的历史点', 'Not enough history for this account') }}
          </p>
        </div>

        <div>
          <p class="mb-2 text-sm font-medium">{{ text('这个账号的倍率变动', 'Rate changes for this account') }}</p>
          <div class="max-h-48 overflow-y-auto rounded-lg border border-gray-200 dark:border-dark-700">
            <table class="w-full text-sm">
              <tbody>
                <tr
                  v-for="change in detailRateChanges"
                  :key="change.id"
                  class="border-b border-gray-200 last:border-b-0 dark:border-dark-700"
                >
                  <td class="p-2 tabular-nums text-gray-500 dark:text-dark-400">× {{ change.old_rate.toFixed(4) }}</td>
                  <td class="p-2 tabular-nums">→ × {{ change.new_rate.toFixed(4) }}</td>
                  <td
                    class="p-2 tabular-nums"
                    :class="change.change_pct > 0 ? 'text-amber-600 dark:text-amber-400' : 'text-emerald-600 dark:text-emerald-400'"
                  >{{ formatPct(change.change_pct) }}</td>
                  <td class="p-2 text-right text-xs tabular-nums text-gray-500 dark:text-dark-400">
                    {{ new Date(change.changed_at).toLocaleString() }}
                  </td>
                </tr>
                <tr v-if="!detailRateChanges.length">
                  <td class="p-3 text-center text-gray-500 dark:text-dark-400">{{ text('暂无记录', 'No records') }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
      <template #footer>
        <div class="flex justify-end gap-2">
          <button type="button" class="btn btn-secondary" @click="closeDetail">{{ text('关闭', 'Close') }}</button>
          <button
            type="button"
            class="btn btn-primary"
            :disabled="!selected || probingID !== null"
            @click="selected && probeAccount(selected)"
          >
            <Icon name="refresh" size="sm" />
            {{ text('立即读取', 'Read now') }}
          </button>
        </div>
      </template>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import DataTable from '@/components/common/DataTable.vue'
import Pagination from '@/components/common/Pagination.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Select from '@/components/common/Select.vue'
import Toggle from '@/components/common/Toggle.vue'
import Icon from '@/components/icons/Icon.vue'
import type { Column } from '@/components/common/types'
import { getPersistedPageSize } from '@/composables/usePersistedPageSize'
import { probeUpstreamBilling } from '@/api/admin/accounts'
import {
  ackAlert,
  deleteAlertRule,
  exportMonitorCsv,
  getHistory,
  getOverview,
  getTrend,
  listAlertRules,
  listAccounts,
  listAlerts,
  listRateChanges,
  sampleNow,
  saveAlertRule,
  type UpstreamAlert,
  type UpstreamAlertRule,
  type UpstreamMonitorAccount,
  type UpstreamMonitorOverview,
  type UpstreamMonitorPoint,
  type UpstreamRateChange,
  type UpstreamTrendPoint,
  type UpstreamUsageSummary,
  type UpstreamUsageWindow,
} from '@/api/admin/upstreamMonitor'
import { CONCRETE_PLATFORM_OPTIONS } from '@/constants/platforms'

const { t, locale } = useI18n()
const text = (zh: string, en: string) => (locale.value.startsWith('zh') ? zh : en)
const tr = (key: string, zh: string, en: string) => {
  const translated = t(key)
  return translated && translated !== key ? translated : text(zh, en)
}

const overview = ref<UpstreamMonitorOverview | null>(null)
const rows = ref<UpstreamMonitorAccount[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = ref(getPersistedPageSize(20))
const search = ref('')
const statusFilter = ref('all')
const platformFilter = ref('all')
const sort = ref('name')
const busy = ref(false)
const sampling = ref(false)
const exporting = ref(false)
const error = ref('')
const probingID = ref<number | null>(null)

const trend = ref<UpstreamTrendPoint[]>([])
const trendDays = ref(7)
const trendUnit = ref('')
const trendDayOptions = [7, 14, 30]

const alerts = ref<UpstreamAlert[]>([])
const alertTotal = ref(0)
const alertPage = ref(1)
const alertPages = ref(1)
const alertStatus = ref('open')

const rulesByAccount = ref<Record<number, UpstreamAlertRule>>({})
const ruleForm = reactive({
  account_id: 0,
  threshold: 0,
  unit: '',
  rate_min_pct: 10,
  usage_min_pct: 20,
  expire_days: 7,
  enabled: false,
})
const savingRule = ref(false)

const rateChanges = ref<UpstreamRateChange[]>([])
const rateTotal = ref(0)
const ratePage = ref(1)
const ratePages = ref(1)
const rateOpen = ref(false)
const rateMinPct = ref('0')

const detailOpen = ref(false)
const selected = ref<UpstreamMonitorAccount | null>(null)
const history = ref<UpstreamMonitorPoint[]>([])
const historyDays = ref(7)
const detailRateChanges = ref<UpstreamRateChange[]>([])

const statusItems = computed(() => [
  { label: text('全部状态', 'All statuses'), value: 'all' },
  { label: tr('admin.upstreamMonitor.status.ok', '正常', 'OK'), value: 'ok' },
  { label: tr('admin.upstreamMonitor.status.pending', '读取中', 'Reading'), value: 'pending' },
  { label: tr('admin.upstreamMonitor.status.stale', '数据过期', 'Stale'), value: 'stale' },
  { label: tr('admin.upstreamMonitor.status.failed', '读取失败', 'Failed'), value: 'failed' },
  { label: tr('admin.upstreamMonitor.status.unsupported', '不支持', 'Unsupported'), value: 'unsupported' },
  { label: tr('admin.upstreamMonitor.status.unknown', '未采集', 'Not sampled'), value: 'unknown' },
])
const platformItems = computed(() => [
  { label: text('全部平台', 'All platforms'), value: 'all' },
  ...CONCRETE_PLATFORM_OPTIONS.map(option => ({ label: option.label, value: option.value })),
])
const sortItems = computed(() => [
  { label: text('按名称', 'By name'), value: 'name' },
  { label: text('余额从低到高', 'Balance low to high'), value: 'balance_asc' },
  { label: text('余额从高到低', 'Balance high to low'), value: 'balance_desc' },
])
const alertStatusItems = computed(() => [
  { label: text('未处理', 'Open'), value: 'open' },
  { label: text('已处理', 'Acked'), value: 'acked' },
  { label: text('全部', 'All'), value: 'all' },
])
const rateMinPctItems = computed(() => [
  { label: text('全部幅度', 'Any move'), value: '0' },
  { label: text('≥ 5%', '≥ 5%'), value: '5' },
  { label: text('≥ 10%', '≥ 10%'), value: '10' },
  { label: text('≥ 20%', '≥ 20%'), value: '20' },
])
const trendUnits = computed(() => {
  const units = new Set<string>()
  for (const point of trend.value) units.add(point.unit || '')
  for (const item of overview.value?.currencies ?? []) units.add(item.unit || '')
  return Array.from(units)
})
const trendUnitItems = computed(() => trendUnits.value.map(unit => ({ label: unit || '—', value: unit })))

const columns = computed<Column[]>(() => [
  { key: 'account', label: text('账号', 'Account'), class: 'w-56' },
  { key: 'balance', label: text('余额', 'Balance'), class: 'w-52' },
  { key: 'status', label: text('状态', 'Status'), class: 'w-36' },
  { key: 'plan', label: text('套餐 / 额度', 'Plan / quota'), class: 'w-40' },
  { key: 'rate', label: text('上游倍率', 'Upstream rate'), class: 'w-36' },
  { key: 'sampled', label: text('最近采样', 'Last sample'), class: 'w-40' },
  { key: 'actions', label: text('操作', 'Actions'), class: 'w-28 text-right' },
])

const moneySymbols: Record<string, string> = { USD: '$', CNY: '¥', EUR: '€', GBP: '£' }
function formatMoney(value: number, unit?: string): string {
  if (!Number.isFinite(value)) return '—'
  const normalized = String(unit || '').trim().toUpperCase()
  const amount = Math.abs(value) >= 1000
    ? value.toLocaleString(undefined, { maximumFractionDigits: 2 })
    : value.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 4 })
  return moneySymbols[normalized] ? `${moneySymbols[normalized]}${amount}` : `${amount} ${normalized}`.trim()
}

function formatPct(value: number): string {
  if (!Number.isFinite(value)) return '—'
  return `${value > 0 ? '+' : ''}${value.toFixed(1)}%`
}

function kindLabel(kind?: string): string {
  switch (kind) {
    case 'sub2api':
      return tr('admin.upstreamMonitor.siteKind.sub2api', 'Sub2API', 'Sub2API')
    case 'newapi':
      return tr('admin.upstreamMonitor.siteKind.newapi', 'New API', 'New API')
    case 'openai_compatible':
      return tr('admin.upstreamMonitor.siteKind.openai_compatible', 'OpenAI 账单', 'OpenAI billing')
    case 'official':
      return tr('admin.upstreamMonitor.siteKind.official', '官方', 'Official')
    case 'custom':
      return tr('admin.upstreamMonitor.siteKind.custom', '自定义', 'Custom')
    default:
      return kind || ''
  }
}

function kindBadgeClass(kind?: string): string {
  if (kind === 'sub2api') return 'badge badge-primary'
  if (kind === 'newapi') return 'badge badge-purple'
  if (kind === 'openai_compatible') return 'badge badge-warning'
  if (kind === 'official') return 'badge badge-success'
  return 'badge badge-gray'
}

function statusLabel(status: string): string {
  const labels: Record<string, [string, string, string]> = {
    ok: ['admin.upstreamMonitor.status.ok', '正常', 'OK'],
    pending: ['admin.upstreamMonitor.status.pending', '读取中', 'Reading'],
    stale: ['admin.upstreamMonitor.status.stale', '数据过期', 'Stale'],
    failed: ['admin.upstreamMonitor.status.failed', '读取失败', 'Failed'],
    unsupported: ['admin.upstreamMonitor.status.unsupported', '不支持', 'Unsupported'],
    unknown: ['admin.upstreamMonitor.status.unknown', '未采集', 'Not sampled'],
  }
  const label = labels[status]
  return label ? tr(label[0], label[1], label[2]) : status
}

function statusBadgeClass(status: string): string {
  if (status === 'ok') return 'badge badge-success'
  if (status === 'pending') return 'badge badge-primary'
  if (status === 'failed') return 'badge badge-danger'
  if (status === 'stale') return 'badge badge-warning'
  return 'badge badge-gray'
}

function alertKindLabel(kind: string): string {
  const labels: Record<string, [string, string]> = {
    balance_low: ['余额偏低', 'Low balance'],
    balance_depleted: ['余额归零', 'Depleted'],
    rate_jump: ['倍率跳变', 'Rate jump'],
    quota_low: ['额度不足', 'Low quota'],
    subscription_expiring: ['即将到期', 'Expiring'],
  }
  const label = labels[kind]
  return label ? text(label[0], label[1]) : kind
}

function usageModeLabel(usage: UpstreamUsageSummary): string {
  if (usage.plan_name) return usage.plan_name
  switch (usage.mode) {
    case 'quota_limited':
      return text('密钥额度', 'Key quota')
    case 'unrestricted':
      return usage.unlimited ? text('不限额度', 'Unlimited') : text('余额模式', 'Wallet')
    default:
      return text('未返回套餐', 'No plan reported')
  }
}

function usageWindowLabel(window: string): string {
  const labels: Record<string, [string, string]> = {
    daily: ['日额度', 'Daily'],
    weekly: ['周额度', 'Weekly'],
    monthly: ['月额度', 'Monthly'],
    '5h': ['5 小时额度', '5h'],
    '1d': ['1 天额度', '1d'],
    '7d': ['7 天额度', '7d'],
  }
  const label = labels[window.toLowerCase()]
  return label ? text(label[0], label[1]) : window
}

function usageTightest(usage?: UpstreamUsageSummary | null): UpstreamUsageWindow | null {
  const windows = usage?.windows ?? []
  if (!windows.length) return null
  return windows.reduce((tightest, item) => (item.remaining_pct < tightest.remaining_pct ? item : tightest), windows[0]!)
}

function usageTightestLabel(usage?: UpstreamUsageSummary | null): string {
  const window = usageTightest(usage)
  if (!window) return ''
  return `${usageWindowLabel(window.window)} ${window.remaining_pct.toFixed(1)}%`
}

function usagePctClass(pct: number): string {
  if (pct <= 5) return 'text-red-600 dark:text-red-400'
  if (pct <= 20) return 'text-amber-600 dark:text-amber-400'
  return 'text-gray-500 dark:text-dark-400'
}

function usageBarClass(pct: number): string {
  if (pct <= 5) return 'bg-red-500'
  if (pct <= 20) return 'bg-amber-400'
  return 'bg-emerald-500'
}

function expiryLabel(value: string): string {
  const target = new Date(value).getTime()
  if (!Number.isFinite(target)) return value
  const days = Math.ceil((target - Date.now()) / 86400000)
  if (days < 0) return text(`已过期 ${Math.abs(days)} 天`, `Expired ${Math.abs(days)}d ago`)
  if (days === 0) return text('今天到期', 'Expires today')
  return text(`${days} 天后到期`, `Expires in ${days}d`)
}

const trendPoints = computed(() => trend.value.filter(point => !trendUnit.value || point.unit === trendUnit.value))
const trendChart = computed(() => {
  const points = trendPoints.value
  if (!points.length) return null
  const width = 720
  const height = 160
  const padX = 10
  const padTop = 10
  const padBottom = 20
  const values = points.map(point => point.balance_close ?? 0)
  const maxBalance = Math.max(...values, 0)
  const minBalance = Math.min(...values, 0)
  const span = maxBalance - minBalance || 1
  const maxSpend = Math.max(...points.map(point => point.spend), 0) || 1
  const step = points.length > 1 ? (width - padX * 2) / (points.length - 1) : 0
  const barWidth = Math.max(3, Math.min(18, ((width - padX * 2) / Math.max(points.length, 1)) * 0.5))
  const line = points.map((point, index) => {
    const x = padX + index * step
    const y = padTop + (1 - ((point.balance_close ?? minBalance) - minBalance) / span) * (height - padTop - padBottom)
    return `${x.toFixed(1)},${y.toFixed(1)}`
  }).join(' ')
  const bars = points.map((point, index) => {
    const barHeight = (point.spend / maxSpend) * (height - padTop - padBottom) * 0.6
    return {
      x: padX + index * step - barWidth / 2,
      y: height - padBottom - barHeight,
      width: barWidth,
      height: Math.max(barHeight, 0),
    }
  })
  const labelStep = Math.ceil(points.length / 7)
  const labels = points.map((point, index) => ({
    x: padX + index * step,
    label: point.day.slice(5),
    show: points.length <= 10 || index % labelStep === 0,
  }))
  return { width, height, line, bars, labels, maxBalance }
})

async function refresh() {
  busy.value = true
  error.value = ''
  try {
    const [nextOverview, nextPage] = await Promise.all([
      getOverview(),
      listAccounts({
        page: page.value,
        pageSize: pageSize.value,
        search: search.value.trim(),
        balanceStatus: statusFilter.value === 'all' ? '' : statusFilter.value,
        platform: platformFilter.value === 'all' ? '' : platformFilter.value,
        sort: sort.value,
      }),
    ])
    overview.value = nextOverview
    rows.value = nextPage.items
    total.value = nextPage.total
    if (nextPage.pages && page.value > nextPage.pages) {
      page.value = nextPage.pages
      await refresh()
    }
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('加载失败', 'Failed to load')
  } finally {
    busy.value = false
  }
}

async function loadTrend() {
  try {
    const result = await getTrend(trendDays.value)
    trend.value = result.points
    if (!trendUnit.value || !result.points.some(point => point.unit === trendUnit.value)) {
      const withBalance = result.points.find(point => point.balance_close != null)
      trendUnit.value = withBalance?.unit ?? result.points[0]?.unit ?? ''
    }
  } catch {
    trend.value = []
  }
}

async function loadAlerts(target = 1) {
  try {
    const result = await listAlerts({
      page: target,
      pageSize: 10,
      days: 30,
      status: alertStatus.value,
    })
    alerts.value = result.items
    alertTotal.value = result.total
    alertPage.value = result.page
    alertPages.value = result.pages || 1
  } catch {
    alerts.value = []
    alertTotal.value = 0
    alertPages.value = 1
  }
}

async function loadRules() {
  try {
    const result = await listAlertRules()
    const map: Record<number, UpstreamAlertRule> = {}
    for (const rule of result.items) map[rule.account_id] = rule
    rulesByAccount.value = map
  } catch {
    rulesByAccount.value = {}
  }
}

async function loadRateChanges(target = 1) {
  try {
    const result = await listRateChanges({
      page: target,
      pageSize: 10,
      days: 7,
      minPct: Number(rateMinPct.value) || undefined,
    })
    rateChanges.value = result.items
    rateTotal.value = result.total
    ratePage.value = result.page
    ratePages.value = result.pages || 1
  } catch {
    rateChanges.value = []
  }
}

function goPage(target: number) {
  if (target < 1) return
  page.value = target
  void refresh()
}

function handlePageSizeChange(size: number) {
  pageSize.value = size
  page.value = 1
  void refresh()
}

async function pullSamples() {
  sampling.value = true
  error.value = ''
  try {
    await sampleNow()
    await Promise.all([refresh(), loadRateChanges(ratePage.value), loadTrend(), loadAlerts(alertPage.value)])
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('采样失败', 'Sampling failed')
  } finally {
    sampling.value = false
  }
}

async function exportCsv() {
  exporting.value = true
  error.value = ''
  try {
    const blob = await exportMonitorCsv({
      search: search.value.trim(),
      balanceStatus: statusFilter.value === 'all' ? '' : statusFilter.value,
      platform: platformFilter.value === 'all' ? '' : platformFilter.value,
      sort: sort.value,
    })
    const url = URL.createObjectURL(blob)
    const link = document.createElement('a')
    link.href = url
    link.download = `upstream-monitor-${new Date().toISOString().slice(0, 10)}.csv`
    link.click()
    URL.revokeObjectURL(url)
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('导出失败', 'Export failed')
  } finally {
    exporting.value = false
  }
}

async function probeAccount(row: UpstreamMonitorAccount) {
  probingID.value = row.account_id
  error.value = ''
  try {
    await probeUpstreamBilling(row.account_id)
    await sampleNow()
    await Promise.all([refresh(), loadRateChanges(ratePage.value), loadTrend(), loadAlerts(alertPage.value)])
    if (selected.value?.account_id === row.account_id) {
      let updated = rows.value.find(item => item.account_id === row.account_id)
      if (!updated) {
        try {
          const unfiltered = await listAccounts({ page: 1, pageSize: 20, search: row.name })
          updated = unfiltered.items.find(item => item.account_id === row.account_id)
        } catch {
          // 回查失败时保留当前选中项
        }
      }
      if (selected.value?.account_id !== row.account_id) return
      if (updated) selected.value = updated
      await loadDetail(row.account_id)
    }
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('读取失败', 'Read failed')
  } finally {
    probingID.value = null
  }
}

async function loadDetail(accountId: number) {
  const [points, changes] = await Promise.all([
    getHistory(accountId, historyDays.value),
    listRateChanges({ page: 1, pageSize: 20, days: 30, accountId }),
  ])
  history.value = points.points
  detailRateChanges.value = changes.items
}

async function openDetail(row: UpstreamMonitorAccount, focusRule = false) {
  selected.value = row
  detailOpen.value = true
  history.value = []
  detailRateChanges.value = []
  const rule = rulesByAccount.value[row.account_id]
  ruleForm.account_id = row.account_id
  const baseBalance = row.balance ?? row.wallet_balance ?? 0
  ruleForm.threshold = rule?.threshold ?? Number((baseBalance * 0.2).toFixed(2))
  ruleForm.unit = rule?.unit ?? (row.unit || '')
  ruleForm.rate_min_pct = rule?.rate_min_pct ?? 10
  ruleForm.usage_min_pct = rule?.usage_min_pct ?? 20
  ruleForm.expire_days = rule?.expire_days ?? 7
  ruleForm.enabled = rule?.enabled ?? false
  try {
    await loadDetail(row.account_id)
  } catch {
    // 历史曲线是可选项，上面的快照摘要仍然可用
  }
  if (focusRule && !rule) {
    void loadRules()
  }
}

async function loadHistory(days: number) {
  if (!selected.value) return
  historyDays.value = days
  try {
    const points = await getHistory(selected.value.account_id, days)
    history.value = points.points
  } catch {
    history.value = []
  }
}

async function saveRule() {
  if (!selected.value) return
  savingRule.value = true
  error.value = ''
  try {
    const saved = await saveAlertRule({
      account_id: ruleForm.account_id,
      threshold: Number(ruleForm.threshold) || 0,
      unit: ruleForm.unit.trim(),
      rate_min_pct: Number(ruleForm.rate_min_pct) || 0,
      usage_min_pct: Number(ruleForm.usage_min_pct) || 0,
      expire_days: Number(ruleForm.expire_days) || 0,
      enabled: ruleForm.enabled,
    })
    rulesByAccount.value = { ...rulesByAccount.value, [saved.account_id]: saved }
    selected.value = { ...selected.value, alert_enabled: saved.enabled, alert_threshold: saved.threshold }
    await Promise.all([refresh(), loadAlerts(alertPage.value)])
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('保存失败', 'Save failed')
  } finally {
    savingRule.value = false
  }
}

async function removeRule() {
  if (!selected.value) return
  const accountId = selected.value.account_id
  savingRule.value = true
  error.value = ''
  try {
    await deleteAlertRule(accountId)
    const next = { ...rulesByAccount.value }
    delete next[accountId]
    rulesByAccount.value = next
    selected.value = { ...selected.value, alert_enabled: false, alert_threshold: null }
    ruleForm.enabled = false
    ruleForm.threshold = 0
    ruleForm.usage_min_pct = 20
    ruleForm.expire_days = 7
    await refresh()
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('删除失败', 'Delete failed')
  } finally {
    savingRule.value = false
  }
}

async function acknowledge(alert: UpstreamAlert) {
  try {
    await ackAlert(alert.id)
    await Promise.all([loadAlerts(alertPage.value), refresh()])
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || text('操作失败', 'Failed')
  }
}

function openAlertAccount(alert: UpstreamAlert) {
  const row = rows.value.find(item => item.account_id === alert.account_id)
  if (row) {
    void openDetail(row, true)
    return
  }
  void refresh().then(() => {
    const found = rows.value.find(item => item.account_id === alert.account_id)
    if (found) void openDetail(found, true)
  })
}

function changeTrendDays(days: number) {
  trendDays.value = days
  void loadTrend()
}

function closeDetail() {
  detailOpen.value = false
  selected.value = null
  history.value = []
  detailRateChanges.value = []
}

const chart = computed(() => {
  const points = history.value
  if (points.length < 2) return null
  const values = points.map(point => point.balance)
  const min = Math.min(...values)
  const max = Math.max(...values)
  const span = max - min || 1
  const width = 600
  const height = 120
  const polyline = points.map((point, index) => {
    const x = (index / (points.length - 1)) * width
    const y = height - ((point.balance - min) / span) * (height - 12) - 6
    return `${x.toFixed(1)},${y.toFixed(1)}`
  }).join(' ')
  return { polyline, min, max }
})

let searchTimer: ReturnType<typeof setTimeout> | undefined
watch([statusFilter, platformFilter, sort], () => { page.value = 1; void refresh() })
watch(search, () => {
  if (searchTimer) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => { page.value = 1; void refresh() }, 300)
})
watch(alertStatus, () => { alertPage.value = 1; void loadAlerts(1) })
watch(rateMinPct, () => { ratePage.value = 1; void loadRateChanges(1) })
watch(rateOpen, open => { if (open && !rateChanges.value.length) void loadRateChanges(1) })

onMounted(() => {
  void refresh()
  void loadRateChanges(1)
  void loadTrend()
  void loadAlerts(1)
  void loadRules()
})
onBeforeUnmount(() => { if (searchTimer) clearTimeout(searchTimer) })
</script>
