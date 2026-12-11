<template>
  <AppLayout>
    <div class="space-y-6">
      <header
        class="page-header mb-0 rounded-3xl bg-white p-5 shadow-sm ring-1 ring-gray-900/5 dark:bg-dark-800 dark:ring-dark-700 sm:p-6"
      >
        <div class="flex flex-wrap items-start justify-between gap-4">
          <div class="min-w-0">
            <h1 class="page-title flex items-center gap-2">
              <span
                class="inline-flex h-8 w-8 items-center justify-center rounded-xl bg-blue-50 text-blue-500 dark:bg-blue-900/30 dark:text-blue-400"
              >
                <Icon name="chartBar" size="sm" />
              </span>
              {{ t('admin.upstreamMonitor.title') }}
            </h1>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <button type="button" class="btn btn-secondary" :disabled="exporting" @click="exportCsv">
              <Icon name="download" size="sm" />
              {{ t('admin.upstreamMonitor.actions.exportCsv') }}
            </button>
            <button type="button" class="btn btn-secondary" :disabled="busy" @click="refresh">
              <Icon name="refresh" size="sm" :class="busy ? 'animate-spin' : ''" />
              {{ t('admin.upstreamMonitor.actions.refresh') }}
            </button>
            <button type="button" class="btn btn-primary" :disabled="sampling" @click="pullSamples">
              <Icon name="check" size="sm" />
              {{ t('admin.upstreamMonitor.actions.recordSnapshot') }}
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

      <section class="grid gap-4 sm:grid-cols-2 xl:grid-cols-3" :aria-label="t('admin.upstreamMonitor.overview.aria')">
        <article class="card p-4">
          <p class="flex items-center text-xs font-medium text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.overview.totalBalance') }}
            <HelpTooltip :content="t('admin.upstreamMonitor.balanceNote')" width-class="w-72" />
          </p>
          <div class="mt-2 space-y-1">
            <p
              v-for="currency in overview?.currencies ?? []"
              :key="currency.unit"
              class="text-xl font-bold tabular-nums text-gray-900 dark:text-white"
            >
              {{ formatMoney(currency.total, currency.unit) }}
            </p>
            <p v-if="!overview?.currencies?.length" class="text-xl font-bold text-gray-400 dark:text-dark-500">—</p>
          </div>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.overview.accountsWithBalance') }}
            {{ overview?.with_balance ?? 0 }} / {{ overview?.total_accounts ?? 0 }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.overview.spendToday') }}</p>
          <div class="mt-2 space-y-1">
            <p v-for="item in overview?.spend ?? []" :key="item.unit" class="text-xl font-bold tabular-nums">
              {{ formatMoney(item.today, item.unit) }}
            </p>
            <p v-if="!overview?.spend?.length" class="text-xl font-bold text-gray-400 dark:text-dark-500">—</p>
          </div>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            <template v-for="(item, index) in overview?.spend ?? []" :key="`7d-${item.unit}`">
              <span v-if="index > 0"> · </span>{{ t('admin.upstreamMonitor.overview.last7Days') }} {{ formatMoney(item.last_7_days, item.unit) }}
            </template>
            <span v-if="!overview?.spend?.length">{{ t('admin.upstreamMonitor.overview.spendDerivedHint') }}</span>
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.overview.openAlerts') }}</p>
          <p
            class="mt-2 text-xl font-bold tabular-nums"
            :class="(overview?.open_alerts ?? 0) > 0 ? 'text-amber-600 dark:text-amber-400' : ''"
          >
            {{ overview?.open_alerts ?? 0 }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.overview.dataHealth') }}</p>
          <p class="mt-2 text-xl font-bold tabular-nums">
            {{ overview?.healthy ?? 0 }}
            <span class="text-sm font-normal text-gray-500 dark:text-dark-400">/ {{ overview?.total_accounts ?? 0 }}</span>
          </p>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.status.stale') }} {{ overview?.stale ?? 0 }} · {{ t('admin.upstreamMonitor.status.failed') }} {{ overview?.failed ?? 0 }} ·
            {{ t('admin.upstreamMonitor.status.unsupported') }} {{ overview?.unsupported ?? 0 }}
            <template v-if="(overview?.exhausted ?? 0) > 0">
              · {{ t('admin.upstreamMonitor.status.exhausted') }} {{ overview?.exhausted }}</template
            ><template v-if="(overview?.pending ?? 0) > 0">
              · {{ t('admin.upstreamMonitor.pendingShort') }} {{ overview?.pending }}</template>
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.overview.rateCoverage') }}</p>
          <p class="mt-2 text-xl font-bold tabular-nums">{{ overview?.rate_known ?? 0 }}</p>
          <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.overview.accountsWithRate') }}
          </p>
        </article>

        <article class="card p-4">
          <p class="text-xs font-medium text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.overview.rateChanges24h') }}</p>
          <p
            class="mt-2 text-xl font-bold tabular-nums"
            :class="(overview?.rate_changes_24h ?? 0) > 0 ? 'text-amber-600 dark:text-amber-400' : ''"
          >
            {{ overview?.rate_changes_24h ?? 0 }}
          </p>
          <p class="mt-2 text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.overview.lastSample') }}
            {{ overview?.last_sample_at ? new Date(overview.last_sample_at).toLocaleString() : '—' }}
          </p>
        </article>
      </section>

      <section v-if="overview?.attention?.length" class="card p-4">
        <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.upstreamMonitor.attention.title') }}</h3>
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
            >{{ formatMoney(item.wallet_balance, item.unit) }}<template v-if="item.unlimited"> ({{ t('admin.upstreamMonitor.wallet.keyUnlimited') }})</template></span>
            <span v-else-if="item.balance !== null" class="tabular-nums text-gray-500 dark:text-dark-400">
              {{ formatMoney(item.balance, item.unit) }}<template v-if="item.unlimited"> ({{ t('admin.upstreamMonitor.wallet.unlimited') }})</template>
            </span>
            <span v-else-if="item.unlimited" class="text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.wallet.unlimited') }}</span>
          </button>
        </div>
      </section>

      <section class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.upstreamMonitor.trend.title') }}</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.trend.hint') }}
            </p>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <Select
              v-if="trendUnits.length > 1"
              v-model="trendUnit"
              :options="trendUnitItems"
              class="w-32"
              :aria-label="t('admin.upstreamMonitor.trend.currencyAria')"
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
            class="h-48 w-full min-w-[520px]"
            role="img"
            :aria-label="t('admin.upstreamMonitor.trend.chartAria')"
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
              class="fill-current text-[10px] text-gray-500 dark:text-dark-400"
            >{{ label.label }}</text>
          </svg>
          <div class="mt-2 flex flex-wrap items-center gap-4 text-xs text-gray-500 dark:text-dark-400">
            <span class="inline-flex items-center gap-1">
              <span class="inline-block h-0.5 w-4 bg-emerald-500" />{{ t('admin.upstreamMonitor.trend.balance') }}
            </span>
            <span class="inline-flex items-center gap-1">
              <span class="inline-block h-2 w-3 rounded-sm bg-amber-400/60" />{{ t('admin.upstreamMonitor.trend.spend') }}
            </span>
            <span class="tabular-nums">
              {{ t('admin.upstreamMonitor.trend.peakBalance') }} {{ formatMoney(trendChart.maxBalance, trendUnit) }}
            </span>
          </div>
        </div>
        <p
          v-else
          class="mt-4 rounded-lg border border-dashed border-gray-300 p-6 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
        >
          {{ t('admin.upstreamMonitor.trend.empty') }}
        </p>
      </section>

      <section class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.upstreamMonitor.alerts.title') }}</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.alerts.hint') }}
            </p>
          </div>
          <div class="flex items-center gap-2">
            <Select
              v-model="alertStatus"
              :options="alertStatusItems"
              class="w-32"
              :aria-label="t('admin.upstreamMonitor.alerts.statusAria')"
            />
            <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.alerts.entries', { count: alertTotal }, alertTotal) }}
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
              <span v-if="alert.acked_at" class="badge badge-gray">{{ t('admin.upstreamMonitor.alerts.acked') }}</span>
              <button
                v-else
                type="button"
                class="btn btn-secondary btn-sm"
                @click="acknowledge(alert)"
              >
                <Icon name="check" size="sm" />
                {{ t('admin.upstreamMonitor.alerts.ack') }}
              </button>
              <button type="button" class="btn btn-ghost btn-sm" @click="openAlertAccount(alert)">
                <Icon name="search" size="sm" />
                {{ t('admin.upstreamMonitor.alerts.open') }}
              </button>
            </div>
          </div>
        </div>
        <p
          v-else
          class="mt-3 rounded-lg border border-dashed border-gray-300 p-4 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
        >
          {{ t('admin.upstreamMonitor.alerts.empty') }}
        </p>

        <div v-if="alertPages > 1" class="mt-3 flex items-center justify-end gap-2 text-xs text-gray-500 dark:text-dark-400">
          <button
            type="button"
            class="btn btn-ghost btn-sm btn-icon"
            :disabled="alertPage <= 1"
            :aria-label="t('admin.upstreamMonitor.alerts.previousPage')"
            @click="loadAlerts(alertPage - 1)"
          >
            <Icon name="chevronLeft" size="sm" />
          </button>
          <span class="tabular-nums">{{ alertPage }} / {{ alertPages }}</span>
          <button
            type="button"
            class="btn btn-ghost btn-sm btn-icon"
            :disabled="alertPage >= alertPages"
            :aria-label="t('admin.upstreamMonitor.alerts.nextPage')"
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
            :placeholder="t('admin.upstreamMonitor.filters.searchPlaceholder')"
            :aria-label="t('admin.upstreamMonitor.filters.searchAria')"
          />
        </div>
        <Select
          v-model="statusFilter"
          :options="statusItems"
          class="w-40"
          :aria-label="t('admin.upstreamMonitor.filters.balanceStatusAria')"
        />
        <Select v-model="platformFilter" :options="platformItems" class="w-40" :aria-label="t('admin.upstreamMonitor.filters.platformAria')" />
        <Select v-model="sort" :options="sortItems" class="w-40" :aria-label="t('admin.upstreamMonitor.filters.sortAria')" />
      </div>

      <section class="card overflow-hidden">
        <DataTable
          :columns="columns"
          :data="rows"
          :loading="busy"
          row-key="account_id"
          :actions-count="3"
          :expanded-keys="expandedKeys"
        >
          <template #cell-account="{ row }">
            <div class="flex min-w-0 flex-wrap items-center gap-1.5 font-medium text-gray-900 dark:text-white">
              <button
                v-if="canExpandRow(row)"
                type="button"
                class="shrink-0 rounded p-0.5 text-gray-400 hover:bg-gray-100 hover:text-gray-600 dark:hover:bg-dark-700 dark:hover:text-dark-200"
                :aria-expanded="isRowExpanded(row)"
                :aria-label="t('admin.upstreamMonitor.channels.toggle', { name: row.name })"
                :title="t('admin.upstreamMonitor.channels.toggle', { name: row.name })"
                data-testid="channel-expand-toggle"
                @click.stop="toggleRowExpanded(row)"
              >
                <Icon :name="isRowExpanded(row) ? 'chevronDown' : 'chevronRight'" size="xs" />
              </button>
              <span class="min-w-0 truncate">{{ row.name }}</span>
              <span v-if="row.upstream_kind" :class="['shrink-0', kindBadgeClass(row.upstream_kind)]">
                {{ kindLabel(row.upstream_kind) }}
              </span>
              <span
                v-if="row.alert_enabled"
                class="shrink-0 text-amber-500"
                :title="t('admin.upstreamMonitor.table.alertEnabledTitle')"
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
            <p
              v-if="row.site && (row.site_channels ?? 1) > 1"
              class="flex min-w-0 flex-wrap items-center gap-1.5 text-xs text-gray-500 dark:text-dark-400"
            >
              <span class="min-w-0 truncate">{{ row.site }}</span>
              <span
                class="badge badge-gray shrink-0"
                :title="t('admin.upstreamMonitor.table.siteChannelsHint')"
              >
                {{ t('admin.upstreamMonitor.table.siteChannels', { count: row.site_channels ?? 1 }) }}
              </span>
            </p>
            <p
              v-if="(row.platforms?.length ?? 0) > 1"
              class="flex min-w-0 flex-wrap items-center gap-1.5 text-xs text-gray-500 dark:text-dark-400"
            >
              <span class="badge badge-gray shrink-0">
                {{ (row.platforms ?? []).join(' + ') }}
              </span>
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
                    {{ t('admin.upstreamMonitor.wallet.unitAssumedShort') }}
                  </span>
                </div>
                <p v-if="row.wallet_balance != null" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ t('admin.upstreamMonitor.wallet.accountWallet') }}
                  {{ formatMoney(row.wallet_balance, row.unit) }}
                </p>
                <p v-else-if="row.wallet_status === 'forbidden'" class="text-xs text-amber-600 dark:text-amber-400">
                  {{ t('admin.upstreamMonitor.wallet.unauthorized') }}
                </p>
              </div>
              <div v-else-if="row.wallet_balance != null" class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >{{ formatMoney(row.wallet_balance, row.unit) }}</span>
                  <span class="badge badge-primary">
                    {{ t('admin.upstreamMonitor.wallet.badge') }}
                  </span>
                  <span v-if="row.unit_assumed" class="badge badge-warning">
                    {{ t('admin.upstreamMonitor.wallet.unitAssumedShort') }}
                  </span>
                </div>
                <p v-if="row.unlimited" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
                </p>
              </div>
              <div v-else class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >{{ row.unlimited ? t('admin.upstreamMonitor.wallet.unlimited') : '—' }}</span>
                </div>
                <p v-if="row.unlimited && row.usage?.used == null" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
                </p>
                <p v-if="row.wallet_status === 'forbidden' && !row.unlimited" class="text-xs text-amber-600 dark:text-amber-400">
                  {{ t('admin.upstreamMonitor.wallet.unauthorized') }}
                </p>
              </div>
            </template>
            <template v-else>
              <div class="space-y-0.5">
                <div class="flex flex-wrap items-center gap-1.5">
                  <p
                    class="font-medium tabular-nums"
                    :class="row.balance_status === 'failed' || row.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-white'"
                  >
                    {{ row.balance === null ? (row.unlimited ? t('admin.upstreamMonitor.wallet.unlimited') : '—') : formatMoney(row.balance, row.unit) }}
                  </p>
                </div>
                <p v-if="row.unlimited && row.usage?.used == null" class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
                  {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
                </p>
                <p
                  v-if="row.wallet_balance != null && (row.balance === null || Math.abs(row.wallet_balance - row.balance) > 0.005)"
                  class="text-xs tabular-nums text-gray-500 dark:text-dark-400"
                >
                  {{ t('admin.upstreamMonitor.wallet.accountWallet') }}
                  {{ formatMoney(row.wallet_balance, row.unit) }}
                </p>
              </div>
            </template>
            <p class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ row.balance_read_at ? new Date(row.balance_read_at).toLocaleString() : t('admin.upstreamMonitor.table.notSampled') }}
            </p>
          </template>

          <template #cell-status="{ row }">
            <span :class="statusBadgeClass(row.balance_status)">{{ statusLabel(row.balance_status) }}</span>
            <p v-if="row.alert_threshold != null" class="mt-1 text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.table.threshold') }} {{ formatMoney(row.alert_threshold, row.unit) }}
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
            <!-- new-api 倍率失败写的是 unsupported，不会走下面的 failed 红色分支；
                 没有倍率但有原因时用灰色小字露出来，不然页面只剩一个「—」。 -->
            <p
              v-if="row.rate === null && row.rate_error && row.rate_status !== 'failed'"
              class="max-w-xs truncate text-xs text-gray-500 dark:text-dark-400"
              :title="row.rate_error"
            >
              {{ row.rate_error }}
            </p>
            <p
              v-if="row.rate_status === 'failed'"
              class="text-xs tabular-nums text-red-600 dark:text-red-400"
            >
              {{ t('admin.upstreamMonitor.status.failed') }}
              <span v-if="row.rate_error"> · {{ row.rate_error }}</span>
            </p>
            <p v-else class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ row.rate_sync_enabled ? t('admin.upstreamMonitor.table.syncOn') : t('admin.upstreamMonitor.table.observeOnly') }}
              <span v-if="row.rate_synced != null"> · {{ t('admin.upstreamMonitor.table.applied') }} × {{ row.rate_synced.toFixed(4) }}</span>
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
                :aria-label="t('admin.upstreamMonitor.table.alertSettings')"
                :title="t('admin.upstreamMonitor.table.alertSettings')"
                @click="openDetail(row, true)"
              >
                <Icon name="bell" size="sm" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                :aria-label="t('admin.upstreamMonitor.table.details')"
                :title="t('admin.upstreamMonitor.table.details')"
                @click="openDetail(row)"
              >
                <Icon name="chartBar" size="sm" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                :aria-label="t('admin.upstreamMonitor.actions.readNow')"
                :title="t('admin.upstreamMonitor.actions.readNow')"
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
                {{ t('admin.upstreamMonitor.table.emptyTitle') }}
              </p>
              <p class="text-sm text-gray-500 dark:text-dark-400">
                {{ t('admin.upstreamMonitor.table.emptyHint') }}
              </p>
            </div>
          </template>

          <!-- 合并行展开区：逐条列出该站点下的渠道，各自的余额与上游倍率。
               数据已在列表响应里，展开不触发任何请求，也不影响排序/筛选/合计。 -->
          <template #row-detail="{ row }">
            <div class="space-y-2" data-testid="channel-detail">
              <p class="text-xs font-medium uppercase tracking-wider text-gray-500 dark:text-dark-400">
                {{ t('admin.upstreamMonitor.channels.title', { count: row.channels?.length ?? 0 }) }}
              </p>

              <!-- 桌面端：子表格 -->
              <div class="hidden md:block">
                <table class="w-full text-sm">
                  <thead>
                    <tr class="border-b border-gray-200 text-left text-xs font-medium uppercase tracking-wider text-gray-500 dark:border-dark-700 dark:text-dark-400">
                      <th scope="col" class="py-1.5 pr-3">{{ t('admin.upstreamMonitor.channels.channel') }}</th>
                      <th scope="col" class="py-1.5 pr-3">{{ t('admin.upstreamMonitor.channels.platform') }}</th>
                      <th scope="col" class="py-1.5 pr-3">{{ t('admin.upstreamMonitor.channels.balance') }}</th>
                      <th scope="col" class="py-1.5 pr-3">{{ t('admin.upstreamMonitor.channels.rate') }}</th>
                      <th scope="col" class="py-1.5 pr-3">{{ t('admin.upstreamMonitor.channels.status') }}</th>
                      <th scope="col" class="py-1.5">{{ t('admin.upstreamMonitor.channels.sampled') }}</th>
                    </tr>
                  </thead>
                  <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
                    <tr v-for="channel in row.channels ?? []" :key="channel.account_id">
                      <td class="py-1.5 pr-3">
                        <span class="font-medium text-gray-900 dark:text-gray-100">{{ channel.name }}</span>
                        <span class="ml-1.5 text-xs tabular-nums text-gray-500 dark:text-dark-400">#{{ channel.account_id }}</span>
                      </td>
                      <td class="py-1.5 pr-3 text-gray-600 dark:text-dark-300">
                        {{ channel.platform }}
                        <span class="text-xs text-gray-400 dark:text-dark-500">· {{ channel.type }}</span>
                      </td>
                      <td class="py-1.5 pr-3 tabular-nums">
                        <span :class="channel.balance_status === 'failed' || channel.balance_status === 'stale' ? 'text-gray-500 dark:text-dark-400' : 'text-gray-900 dark:text-gray-100'">
                          {{ channelBalanceLabel(channel) }}
                        </span>
                        <span v-if="channel.balance_error" class="ml-1.5 text-xs text-amber-600 dark:text-amber-400" :title="channel.balance_error">
                          {{ t('admin.upstreamMonitor.channels.readFailed') }}
                        </span>
                        <!-- 金额来自账户钱包、Key 本身不限额时补副行，避免把钱包余额误读成 Key 额度。 -->
                        <span v-if="channelUnlimitedNote(channel)" class="ml-1.5 text-xs text-gray-400 dark:text-dark-500">
                          {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
                        </span>
                      </td>
                      <td class="py-1.5 pr-3 tabular-nums">
                        <span
                          :class="channel.rate === null ? 'text-gray-400 dark:text-dark-500' : 'text-gray-900 dark:text-gray-100'"
                          :title="channel.rate_error || undefined"
                        >
                          {{ channelRateLabel(channel) }}
                        </span>
                      </td>
                      <td class="py-1.5 pr-3">
                        <span :class="statusBadgeClass(channel.balance_status)">{{ statusLabel(channel.balance_status) }}</span>
                      </td>
                      <td class="py-1.5 tabular-nums text-gray-600 dark:text-dark-300">
                        {{ channel.last_sampled_at ? new Date(channel.last_sampled_at).toLocaleString() : t('admin.upstreamMonitor.table.notSampled') }}
                      </td>
                    </tr>
                  </tbody>
                </table>
              </div>

              <!-- 移动端：两行卡片式，不横向滚动 -->
              <div class="space-y-2 md:hidden">
                <div
                  v-for="channel in row.channels ?? []"
                  :key="channel.account_id"
                  class="rounded border border-gray-200 p-2.5 dark:border-dark-700"
                >
                  <p class="flex min-w-0 flex-wrap items-baseline gap-1.5">
                    <span class="min-w-0 truncate font-medium text-gray-900 dark:text-gray-100">{{ channel.name }}</span>
                    <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">#{{ channel.account_id }}</span>
                    <span class="text-xs text-gray-400 dark:text-dark-500">· {{ channel.platform }} · {{ channel.type }}</span>
                  </p>
                  <p class="mt-1 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs tabular-nums">
                    <span class="text-gray-500 dark:text-dark-400">
                      {{ t('admin.upstreamMonitor.channels.balance') }}
                      <span class="text-gray-900 dark:text-gray-100">{{ channelBalanceLabel(channel) }}</span>
                      <span v-if="channelUnlimitedNote(channel)" class="ml-1 text-gray-400 dark:text-dark-500">
                        {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
                      </span>
                    </span>
                    <span class="text-gray-500 dark:text-dark-400">
                      {{ t('admin.upstreamMonitor.channels.rate') }}
                      <span
                        :class="channel.rate === null ? 'text-gray-400 dark:text-dark-500' : 'text-gray-900 dark:text-gray-100'"
                        :title="channel.rate_error || undefined"
                      >{{ channelRateLabel(channel) }}</span>
                    </span>
                    <span :class="statusBadgeClass(channel.balance_status)">{{ statusLabel(channel.balance_status) }}</span>
                    <span class="text-gray-500 dark:text-dark-400">
                      {{ channel.last_sampled_at ? new Date(channel.last_sampled_at).toLocaleString() : t('admin.upstreamMonitor.table.notSampled') }}
                    </span>
                  </p>
                </div>
              </div>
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
          <span class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.upstreamMonitor.rateHistory.title') }}</span>
          <span class="text-xs tabular-nums text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.rateHistory.summary', { count: rateTotal }, rateTotal) }}
          </span>
        </button>
        <div v-if="rateOpen" class="mt-3 space-y-3">
          <div class="flex flex-wrap items-center gap-2">
            <Select
              v-model="rateMinPct"
              :options="rateMinPctItems"
              class="w-40"
              :aria-label="t('admin.upstreamMonitor.rateHistory.minMoveAria')"
            />
          </div>
          <div class="table-container">
            <table class="table">
              <thead>
                <tr>
                  <th>{{ t('admin.upstreamMonitor.rateHistory.account') }}</th>
                  <th>{{ t('admin.upstreamMonitor.rateHistory.previous') }}</th>
                  <th>{{ t('admin.upstreamMonitor.rateHistory.current') }}</th>
                  <th>{{ t('admin.upstreamMonitor.rateHistory.move') }}</th>
                  <th>{{ t('admin.upstreamMonitor.rateHistory.when') }}</th>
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
                    {{ t('admin.upstreamMonitor.rateHistory.empty') }}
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
              :aria-label="t('admin.upstreamMonitor.alerts.previousPage')"
              @click="loadRateChanges(ratePage - 1)"
            >
              <Icon name="chevronLeft" size="sm" />
            </button>
            <span class="tabular-nums">{{ ratePage }} / {{ ratePages }}</span>
            <button
              type="button"
              class="btn btn-ghost btn-sm btn-icon"
              :disabled="ratePage >= ratePages"
              :aria-label="t('admin.upstreamMonitor.alerts.nextPage')"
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
              {{ selected.upstream_kind === 'newapi' && selected.balance === null && selected.wallet_balance != null ? t('admin.upstreamMonitor.wallet.accountWallet') : t('admin.upstreamMonitor.detail.currentBalance') }}
            </p>
            <p class="mt-1 text-xl font-bold tabular-nums text-gray-900 dark:text-white">
              <template v-if="selected.upstream_kind === 'newapi' && selected.balance === null && selected.wallet_balance != null">
                {{ formatMoney(selected.wallet_balance, selected.unit) }}
              </template>
              <template v-else>
                {{ selected.balance === null ? (selected.unlimited ? t('admin.upstreamMonitor.wallet.unlimited') : '—') : formatMoney(selected.balance, selected.unit) }}
              </template>
            </p>
            <p v-if="selected.unlimited" class="mt-1 text-xs tabular-nums text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.wallet.keyUnlimited') }}
            </p>
            <p v-if="selected.upstream_kind === 'newapi'" class="mt-1 text-xs tabular-nums text-gray-500 dark:text-dark-400">
              <template v-if="selected.balance !== null && selected.wallet_balance != null">
                {{ t('admin.upstreamMonitor.wallet.accountWallet') }}: {{ formatMoney(selected.wallet_balance, selected.unit) }}
              </template>
              <template v-else>
                {{ t('admin.upstreamMonitor.wallet.keyQuota') }}: {{ selected.balance === null ? '—' : formatMoney(selected.balance, selected.unit) }}
              </template>
              <template v-if="selected.wallet_balance == null && selected.wallet_status === 'forbidden'">
                · {{ t('admin.upstreamMonitor.wallet.unauthorized') }}
              </template>
            </p>
            <p v-if="selected.unit_assumed" class="mt-1 text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.wallet.unitAssumedNote') }}
            </p>
            <span class="mt-2 inline-flex" :class="statusBadgeClass(selected.balance_status)">
              {{ statusLabel(selected.balance_status) }}
            </span>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
            <p class="text-xs text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.upstreamRate') }}</p>
            <p class="mt-1 text-xl font-bold tabular-nums text-gray-900 dark:text-white">
              {{ selected.rate === null ? '—' : `× ${selected.rate.toFixed(4)}` }}
            </p>
            <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
              {{ selected.rate_sync_enabled ? t('admin.upstreamMonitor.detail.rateSyncEnabled') : t('admin.upstreamMonitor.detail.observeOnly') }}
            </p>
          </div>
        </div>

        <section v-if="selected.usage" class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h4 class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('admin.upstreamMonitor.detail.planAndQuota') }}</h4>
            <span v-if="selected.usage.key_status" class="badge badge-gray">{{ selected.usage.key_status }}</span>
          </div>
          <dl class="mt-2 grid grid-cols-2 gap-2 text-sm">
            <div>
              <dt class="text-xs text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.plan') }}</dt>
              <dd>{{ selected.usage.plan_name || usageModeLabel(selected.usage) }}</dd>
            </div>
            <div>
              <dt class="text-xs text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.expires') }}</dt>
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
              <p v-if="window.reset_at" class="mt-0.5 text-xs tabular-nums text-gray-500 dark:text-dark-400">
                {{ t('admin.upstreamMonitor.detail.resets') }} {{ new Date(window.reset_at).toLocaleString() }}
              </p>
            </div>
          </div>
          <p v-else-if="selected.usage.limit != null" class="mt-2 text-sm tabular-nums">
            {{ t('admin.upstreamMonitor.detail.keyQuota') }}: {{ formatMoney(selected.usage.used ?? 0, selected.usage.unit) }} /
            {{ formatMoney(selected.usage.limit, selected.usage.unit) }}
            <span v-if="selected.usage.min_remaining_pct != null" class="text-gray-500 dark:text-dark-400">
              · {{ t('admin.upstreamMonitor.detail.remaining') }} {{ selected.usage.min_remaining_pct.toFixed(1) }}%
            </span>
          </p>
          <p v-else class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.detail.noQuotaWindow') }}
          </p>
        </section>

        <dl class="grid grid-cols-1 gap-2 text-sm sm:grid-cols-3">
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.platform') }}</dt>
            <dd>{{ selected.platform }} · {{ selected.type }}</dd>
          </div>
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.siteKind.label') }}
            </dt>
            <dd class="mt-0.5">
              <span v-if="selected.upstream_kind" :class="kindBadgeClass(selected.upstream_kind)">
                {{ kindLabel(selected.upstream_kind) }}
              </span>
              <span v-else class="text-gray-500 dark:text-dark-400">—</span>
            </dd>
          </div>
          <div>
            <dt class="text-xs text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.accountStatus') }}</dt>
            <dd>{{ selected.status }}</dd>
          </div>
        </dl>

        <p
          v-if="selected.balance_error"
          class="flex items-start gap-2 rounded-lg border border-gray-200 p-3 text-sm text-amber-700 dark:border-dark-700 dark:text-amber-400"
        >
          <Icon name="exclamationCircle" size="sm" class="mt-0.5 shrink-0" />
          <span class="min-w-0 break-words">{{ selected.balance_error }}</span>
        </p>

        <section class="rounded-lg border border-gray-200 p-3 dark:border-dark-700">
          <div class="flex items-center justify-between">
            <h4 class="text-sm font-semibold text-gray-900 dark:text-white">
              {{ t('admin.upstreamMonitor.detail.alertsTitle') }}
            </h4>
            <span v-if="selected.alert_enabled" class="badge badge-warning">{{ t('admin.upstreamMonitor.detail.enabled') }}</span>
          </div>
          <div class="mt-3 grid gap-3 sm:grid-cols-3">
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.detail.balanceThreshold') }}
              <input v-model.number="ruleForm.threshold" type="number" min="0" step="0.01" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.detail.currency') }}
              <input v-model="ruleForm.unit" type="text" class="input mt-1 w-full" :placeholder="selected.unit || 'USD'" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.detail.rateAlertMove') }}
              <input v-model.number="ruleForm.rate_min_pct" type="number" min="0" max="100" step="1" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.detail.quotaRemaining') }}
              <input v-model.number="ruleForm.usage_min_pct" type="number" min="0" max="100" step="1" class="input mt-1 w-full" />
            </label>
            <label class="text-xs text-gray-500 dark:text-dark-400">
              {{ t('admin.upstreamMonitor.detail.expiryLead') }}
              <input v-model.number="ruleForm.expire_days" type="number" min="0" max="365" step="1" class="input mt-1 w-full" />
            </label>
          </div>
          <div class="mt-3 flex flex-wrap items-center justify-between gap-2">
            <label class="inline-flex items-center gap-2 text-sm">
              <Toggle v-model="ruleForm.enabled" />
              <span>{{ t('admin.upstreamMonitor.detail.enableAlerts') }}</span>
            </label>
            <div class="flex items-center gap-2">
              <button
                v-if="rulesByAccount[selected.account_id]"
                type="button"
                class="btn btn-danger btn-sm"
                @click="removeRule"
              >
                {{ t('admin.upstreamMonitor.detail.deleteRule') }}
              </button>
              <button type="button" class="btn btn-primary btn-sm" :disabled="savingRule" @click="saveRule">
                {{ t('admin.upstreamMonitor.detail.saveRule') }}
              </button>
            </div>
          </div>
          <p class="mt-2 text-xs text-gray-500 dark:text-dark-400">
            {{ t('admin.upstreamMonitor.detail.ruleHint') }}
          </p>
        </section>

        <div>
          <div class="mb-2 flex items-center justify-between">
            <p class="text-sm font-medium">{{ t('admin.upstreamMonitor.detail.balanceHistory') }}</p>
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
          <svg v-if="chart" viewBox="0 0 600 120" class="h-32 w-full" role="img" :aria-label="t('admin.upstreamMonitor.detail.historyChartAria')">
            <polyline :points="chart.polyline" fill="none" class="stroke-emerald-500" stroke-width="2" />
          </svg>
          <p
            v-else
            class="rounded-lg border border-dashed border-gray-300 p-3 text-center text-sm text-gray-500 dark:border-dark-600 dark:text-dark-400"
          >
            {{ t('admin.upstreamMonitor.detail.notEnoughHistory') }}
          </p>
        </div>

        <div>
          <p class="mb-2 text-sm font-medium">{{ t('admin.upstreamMonitor.detail.rateChanges') }}</p>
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
                  <td class="p-3 text-center text-gray-500 dark:text-dark-400">{{ t('admin.upstreamMonitor.detail.noRecords') }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
      <template #footer>
        <div class="flex justify-end gap-2">
          <button type="button" class="btn btn-secondary" @click="closeDetail">{{ t('admin.upstreamMonitor.actions.close') }}</button>
          <button
            type="button"
            class="btn btn-primary"
            :disabled="!selected || probingID !== null"
            @click="selected && probeAccount(selected)"
          >
            <Icon name="refresh" size="sm" />
            {{ t('admin.upstreamMonitor.actions.readNow') }}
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
import HelpTooltip from '@/components/common/HelpTooltip.vue'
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
  type UpstreamMonitorChannel,
  type UpstreamMonitorOverview,
  type UpstreamMonitorPoint,
  type UpstreamRateChange,
  type UpstreamTrendPoint,
  type UpstreamUsageSummary,
  type UpstreamUsageWindow,
} from '@/api/admin/upstreamMonitor'
import { CONCRETE_PLATFORM_OPTIONS } from '@/constants/platforms'
import { resolveChannelBalance } from './upstreamMonitorChannelBalance'

const { t } = useI18n()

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

// 合并行的展开状态：默认全部收起；只在本次会话里记忆（不写 localStorage）。
// 展开/收起纯前端状态，数据已在列表响应里，不会触发任何请求。
const expandedKeys = ref<number[]>([])

// 只有真正的合并行才给箭头：site_channels > 1 且后端确实下发了明细。
// channels 缺失或为空说明后端筛选把渠道滤掉了，此时不给箭头、也不显示空表格。
function canExpandRow(row: UpstreamMonitorAccount): boolean {
  return (row.site_channels ?? 1) > 1 && (row.channels?.length ?? 0) > 0
}

function isRowExpanded(row: UpstreamMonitorAccount): boolean {
  return expandedKeys.value.includes(row.account_id)
}

function toggleRowExpanded(row: UpstreamMonitorAccount): void {
  const index = expandedKeys.value.indexOf(row.account_id)
  if (index >= 0) expandedKeys.value.splice(index, 1)
  else expandedKeys.value.push(row.account_id)
}

// 逐渠道余额：Key 余额 → 账户余额（站点级）→ 「无限额度」→ 「—」。
// 站点行早就会回退到 wallet_balance；渠道行补齐同一口径，否则同一站点下
// 「代表渠道有金额、其它渠道只显示无限额度」（远桥云 122/123/125 就是这个现象）。
function channelBalanceLabel(channel: UpstreamMonitorChannel): string {
  const view = resolveChannelBalance(channel)
  switch (view.source) {
    case 'key':
      return formatMoney(view.amount as number, channel.unit)
    case 'account_wallet':
      return `${formatMoney(view.amount as number, channel.unit)} · ${t('admin.upstreamMonitor.wallet.accountWallet')}`
    case 'unlimited':
      return t('admin.upstreamMonitor.wallet.unlimited')
    default:
      return '—'
  }
}

// 金额已显示但 Key 不限额时，页面加「Key 不限额」副行。
function channelUnlimitedNote(channel: UpstreamMonitorChannel): boolean {
  return resolveChannelBalance(channel).unlimitedNote
}

// 逐渠道倍率：null → 「—」（title 上给脱敏后的 rate_error）。
function channelRateLabel(channel: UpstreamMonitorChannel): string {
  if (channel.rate === null || channel.rate === undefined) return '—'
  return `× ${channel.rate.toFixed(4)}`
}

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
  { label: t('admin.upstreamMonitor.filters.allStatuses'), value: 'all' },
  { label: t('admin.upstreamMonitor.status.ok'), value: 'ok' },
  { label: t('admin.upstreamMonitor.status.unlimited'), value: 'unlimited' },
  { label: t('admin.upstreamMonitor.status.pending'), value: 'pending' },
  { label: t('admin.upstreamMonitor.status.stale'), value: 'stale' },
  { label: t('admin.upstreamMonitor.status.failed'), value: 'failed' },
  { label: t('admin.upstreamMonitor.status.unsupported'), value: 'unsupported' },
  { label: t('admin.upstreamMonitor.status.unknown'), value: 'unknown' },
  { label: t('admin.upstreamMonitor.status.exhausted'), value: 'exhausted' },
  { label: t('admin.upstreamMonitor.status.disabled'), value: 'disabled' },
])
const platformItems = computed(() => [
  { label: t('admin.upstreamMonitor.filters.allPlatforms'), value: 'all' },
  ...CONCRETE_PLATFORM_OPTIONS.map(option => ({ label: option.label, value: option.value })),
])
const sortItems = computed(() => [
  { label: t('admin.upstreamMonitor.filters.sortName'), value: 'name' },
  { label: t('admin.upstreamMonitor.filters.sortBalanceAsc'), value: 'balance_asc' },
  { label: t('admin.upstreamMonitor.filters.sortBalanceDesc'), value: 'balance_desc' },
])
const alertStatusItems = computed(() => [
  { label: t('admin.upstreamMonitor.alerts.statusOpen'), value: 'open' },
  { label: t('admin.upstreamMonitor.alerts.statusAcked'), value: 'acked' },
  { label: t('admin.upstreamMonitor.alerts.statusAll'), value: 'all' },
])
const rateMinPctItems = computed(() => [
  { label: t('admin.upstreamMonitor.rateHistory.anyMove'), value: '0' },
  { label: '≥ 5%', value: '5' },
  { label: '≥ 10%', value: '10' },
  { label: '≥ 20%', value: '20' },
])
const trendUnits = computed(() => {
  const units = new Set<string>()
  for (const point of trend.value) units.add(point.unit || '')
  for (const item of overview.value?.currencies ?? []) units.add(item.unit || '')
  return Array.from(units)
})
const trendUnitItems = computed(() => trendUnits.value.map(unit => ({ label: unit || '—', value: unit })))

const columns = computed<Column[]>(() => [
  { key: 'account', label: t('admin.upstreamMonitor.table.account'), class: 'w-56' },
  { key: 'balance', label: t('admin.upstreamMonitor.table.balance'), class: 'w-52' },
  { key: 'status', label: t('admin.upstreamMonitor.table.status'), class: 'w-36' },
  { key: 'plan', label: t('admin.upstreamMonitor.table.plan'), class: 'w-40' },
  { key: 'rate', label: t('admin.upstreamMonitor.table.rate'), class: 'w-36' },
  { key: 'sampled', label: t('admin.upstreamMonitor.table.sampled'), class: 'w-40' },
  { key: 'actions', label: t('admin.upstreamMonitor.table.actions'), class: 'w-28 text-right' },
])

const moneySymbols: Record<string, string> = { USD: '$', CNY: '¥', EUR: '€', GBP: '£' }
// 无限套餐的余额列只显示「无限额度」，不拼接已用金额（主人 m138/#928 要求）；
// used 仍照旧写在快照里，供排查与 CSV 导出使用。
// 负数（欠费透支）要显示成 -$3.20 而不是 $-3.20：符号放货币符号前面，
// 读起来才像「欠了 3.2 美元」，而不是一个格式错误的金额。
function formatMoney(value: number, unit?: string): string {
  if (!Number.isFinite(value)) return '—'
  const normalized = String(unit || '').trim().toUpperCase()
  const amount = Math.abs(value) >= 1000
    ? value.toLocaleString(undefined, { maximumFractionDigits: 2 })
    : value.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 4 })
  const symbol = moneySymbols[normalized]
  if (!symbol) return `${amount} ${normalized}`.trim()
  return value < 0 ? `-${symbol}${amount.slice(1)}` : `${symbol}${amount}`
}

function formatPct(value: number): string {
  if (!Number.isFinite(value)) return '—'
  return `${value > 0 ? '+' : ''}${value.toFixed(1)}%`
}

function kindLabel(kind?: string): string {
  switch (kind) {
    case 'sub2api':
      return t('admin.upstreamMonitor.siteKind.sub2api')
    case 'newapi':
      return t('admin.upstreamMonitor.siteKind.newapi')
    case 'openai_compatible':
      return t('admin.upstreamMonitor.siteKind.openai_compatible')
    case 'official':
      return t('admin.upstreamMonitor.siteKind.official')
    case 'custom':
      return t('admin.upstreamMonitor.siteKind.custom')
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
  const labels: Record<string, string> = {
    ok: 'admin.upstreamMonitor.status.ok',
    unlimited: 'admin.upstreamMonitor.status.unlimited',
    pending: 'admin.upstreamMonitor.status.pending',
    stale: 'admin.upstreamMonitor.status.stale',
    failed: 'admin.upstreamMonitor.status.failed',
    unsupported: 'admin.upstreamMonitor.status.unsupported',
    unknown: 'admin.upstreamMonitor.status.unknown',
    exhausted: 'admin.upstreamMonitor.status.exhausted',
    disabled: 'admin.upstreamMonitor.status.disabled',
  }
  const key = labels[status]
  return key ? t(key) : status
}

function statusBadgeClass(status: string): string {
  if (status === 'ok') return 'badge badge-success'
  if (status === 'unlimited') return 'badge badge-gray'
  if (status === 'pending') return 'badge badge-primary'
  if (status === 'failed') return 'badge badge-danger'
  if (status === 'stale') return 'badge badge-warning'
  // 额度耗尽比「读取失败」更需要人看：账户可能已经在欠费扣款，
  // 但它的颜色要和 failed 区分开，所以用紫色而不是红色。
  if (status === 'exhausted') return 'badge badge-purple'
  // disabled = 压根没开探测，是配置状态不是故障，灰色即可。
  if (status === 'disabled') return 'badge badge-gray'
  return 'badge badge-gray'
}

function alertKindLabel(kind: string): string {
  const labels: Record<string, string> = {
    balance_low: 'admin.upstreamMonitor.alertKind.balanceLow',
    balance_depleted: 'admin.upstreamMonitor.alertKind.balanceDepleted',
    rate_jump: 'admin.upstreamMonitor.alertKind.rateJump',
    quota_low: 'admin.upstreamMonitor.alertKind.quotaLow',
    subscription_expiring: 'admin.upstreamMonitor.alertKind.subscriptionExpiring',
  }
  const key = labels[kind]
  return key ? t(key) : kind
}

function usageModeLabel(usage: UpstreamUsageSummary): string {
  if (usage.plan_name) return usage.plan_name
  switch (usage.mode) {
    case 'quota_limited':
      return t('admin.upstreamMonitor.usageMode.keyQuota')
    case 'unrestricted':
      return usage.unlimited ? t('admin.upstreamMonitor.usageMode.unlimited') : t('admin.upstreamMonitor.usageMode.wallet')
    default:
      return t('admin.upstreamMonitor.usageMode.noPlan')
  }
}

function usageWindowLabel(window: string): string {
  const labels: Record<string, string> = {
    daily: 'admin.upstreamMonitor.usageWindow.daily',
    weekly: 'admin.upstreamMonitor.usageWindow.weekly',
    monthly: 'admin.upstreamMonitor.usageWindow.monthly',
    '5h': 'admin.upstreamMonitor.usageWindow.fiveHour',
    '1d': 'admin.upstreamMonitor.usageWindow.oneDay',
    '7d': 'admin.upstreamMonitor.usageWindow.sevenDay',
  }
  const key = labels[window.toLowerCase()]
  return key ? t(key) : window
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
  if (days < 0) return t('admin.upstreamMonitor.expiry.expired', { days: Math.abs(days) })
  if (days === 0) return t('admin.upstreamMonitor.expiry.today')
  return t('admin.upstreamMonitor.expiry.inDays', { days })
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.load')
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.sample')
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.export')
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.read')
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.save')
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
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.remove')
  } finally {
    savingRule.value = false
  }
}

async function acknowledge(alert: UpstreamAlert) {
  try {
    await ackAlert(alert.id)
    await Promise.all([loadAlerts(alertPage.value), refresh()])
  } catch (cause) {
    error.value = (cause as { message?: string })?.message || t('admin.upstreamMonitor.errors.action')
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
