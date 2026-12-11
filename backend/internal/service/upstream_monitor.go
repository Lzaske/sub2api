package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Upstream monitor is a light read model over the upstream billing probe that
// accounts already collect. It never calls an upstream by itself: the existing
// probe owns every network request, and this service only aggregates the stored
// snapshots plus a bounded history for the operations center page.
const (
	upstreamMonitorSampleInterval   = 5 * time.Minute
	upstreamMonitorSampleMaxAge     = 30 * time.Minute
	upstreamMonitorSampleRetention  = 14 * 24 * time.Hour
	upstreamMonitorRateRetention    = 90 * 24 * time.Hour
	upstreamMonitorLeaderLockKey    = "upstream:monitor:sampler:leader"
	upstreamMonitorLeaderLockTTL    = 4 * time.Minute
	upstreamMonitorDefaultHistory   = 7 * 24 * time.Hour
	upstreamMonitorMaxHistory       = 30 * 24 * time.Hour
	upstreamMonitorMaxHistoryPoints = 240
	upstreamMonitorMaxPageSize      = 200

	// Second batch: spend rollups and alerts. All windows stay bounded so the
	// page never reads the full sample history.
	upstreamMonitorDailyRetention  = 120 * 24 * time.Hour
	upstreamMonitorAlertRetention  = 90 * 24 * time.Hour
	upstreamMonitorAlertCooldown   = 6 * time.Hour
	upstreamMonitorRateAlertMinPct = 10.0
	upstreamMonitorBeijingOffset   = 8 * time.Hour

	// Third batch: plan, quota and subscription state stays read-only here. The
	// probe already parses /v1/usage; these limits only bound what the page
	// shows and when the sampler raises a quota or expiry alert.
	upstreamMonitorUsageAlertMinPct = 20.0
	upstreamMonitorExpireAlertDays  = 7
	upstreamMonitorUsageAlertMaxAge = 24 * time.Hour
	upstreamMonitorExportMaxRows    = 5000
)

// UpstreamMonitorBeijingZone is the fixed +08:00 day boundary used for "today"
// spend and the daily rollup. A fixed offset keeps the rollup stable on servers
// that run in UTC and do not ship a tz database.
var UpstreamMonitorBeijingZone = time.FixedZone("CST", int(upstreamMonitorBeijingOffset/time.Second))

const (
	UpstreamBalanceStatusOK          = "ok"
	UpstreamBalanceStatusUnlimited   = "unlimited"
	UpstreamBalanceStatusPending     = "pending"
	UpstreamBalanceStatusStale       = "stale"
	UpstreamBalanceStatusFailed      = "failed"
	UpstreamBalanceStatusUnsupported = "unsupported"
	UpstreamBalanceStatusUnknown     = "unknown"
	// UpstreamBalanceStatusExhausted 表示探测成功、读到了明确的剩余金额，而金额
	// <= 0（余额为 0 或已经欠费透支）。它不是 failed：上游好好地回答了「你还剩
	// 多少钱」，只是答案是「没了」或「负数」。
	UpstreamBalanceStatusExhausted = "exhausted"
	// UpstreamBalanceStatusDisabled 表示这个账号压根没开自动探测，因此没有任何
	// 余额可读。它必须与 unknown（开了探测但一个可信数字都没读到）分开：前者
	// 不需要排障，后者需要。
	UpstreamBalanceStatusDisabled = "disabled"
)

// UpstreamMonitorFilter is the account list query. Empty strings mean "all".
type UpstreamMonitorFilter struct {
	Platform      string
	AccountType   string
	AccountStatus string
	Search        string
	BalanceStatus string
	Sort          string
	Page          int
	PageSize      int
}

// UpstreamMonitorAccount is one upstream account row with the balance and rate
// captured by the billing probe. All optional fields are nil until the probe
// has produced a value, so the UI does not have to guess a zero balance.
type UpstreamMonitorAccount struct {
	AccountID       int64      `json:"account_id"`
	Name            string     `json:"name"`
	Notes           string     `json:"notes,omitempty"`
	Platform        string     `json:"platform"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	UpstreamKind    string     `json:"upstream_kind,omitempty"`
	Balance         *float64   `json:"balance"`
	WalletBalance   *float64   `json:"wallet_balance,omitempty"`
	WalletStatus    string     `json:"wallet_status,omitempty"`
	UnitAssumed     bool       `json:"unit_assumed,omitempty"`
	Unlimited       bool       `json:"unlimited"`
	Unit            string     `json:"unit"`
	BalanceStatus   string     `json:"balance_status"`
	BalanceReadAt   *time.Time `json:"balance_read_at"`
	BalanceFreshTo  *time.Time `json:"balance_fresh_until"`
	BalanceError    string     `json:"balance_error,omitempty"`
	Rate            *float64   `json:"rate"`
	RateStatus      string     `json:"rate_status,omitempty"`
	RateSynced      *float64   `json:"rate_synced,omitempty"`
	RateReadAt      *time.Time `json:"rate_read_at"`
	RateError       string     `json:"rate_error,omitempty"`
	RateSyncEnabled bool       `json:"rate_sync_enabled"`
	LastSampledAt   *time.Time `json:"last_sampled_at,omitempty"`
	AlertThreshold  *float64   `json:"alert_threshold,omitempty"`
	AlertEnabled    bool       `json:"alert_enabled"`
	// Site 是账号 base_url 的主机名（去掉协议与路径）。同一个 Site 的多个渠道
	// 共用一份站点余额，列表与合计都按 Site 合并，避免同一份钱被重复显示。
	Site string `json:"site,omitempty"`
	// SiteChannels 是这一行代表的渠道数：仅当列表已按 Site 合并时才有值；
	// 大于 1 表示这一行是某个站点的合并行。
	SiteChannels int64 `json:"site_channels,omitempty"`
	// Platforms 是合并行里出现过的平台（去重、升序）。同一站点可以挂多个
	// 供应商（platform）的渠道，合并成一行后由它说明组内有哪几个平台；
	// 单渠道行只有它自己的平台。
	Platforms []string `json:"platforms,omitempty"`
	// Usage is the plan, quota windows and expiry already present in the
	// stored balance snapshot; it is nil for upstreams that report none.
	Usage *UpstreamUsageSummary `json:"usage,omitempty"`
	// Channels 是合并行展开后逐条渠道的明细。只在 SiteChannels > 1 时填充
	// （单渠道行不带这个键），让页面的下拉箭头能列出每个渠道自己的余额与
	// 上游倍率。它与 SiteChannels 同源同筛选，因此 len(Channels) == SiteChannels。
	Channels []UpstreamMonitorChannel `json:"channels,omitempty"`
}

// UpstreamMonitorChannel 是合并行里的一条渠道明细：它自己的余额、自己的上游
// 倍率、自己的最近采样时间。顶层合并行只显示代表渠道的快照（不取平均、不相加），
// 逐渠道差异要看这里。
//
// 刻意不带 unit_assumed（逐渠道展示没有意义）与 rate_synced（那是「本行同步
// 口径」用的，放进明细会让人误以为是另一个倍率）。
type UpstreamMonitorChannel struct {
	AccountID    int64    `json:"account_id"`
	Name         string   `json:"name"`
	Platform     string   `json:"platform"`
	Type         string   `json:"type"`
	Status       string   `json:"status"`
	UpstreamKind string   `json:"upstream_kind,omitempty"`
	Balance      *float64 `json:"balance"`
	// WalletBalance 是这个渠道背后的账户钱包余额（new-api 的 wallet_balance）。
	// 无限额度套餐的 Key 自身读不到 balance，但钱包里还有钱；页面据此回退，
	// 免得同一站点下只有代表渠道有金额、其它渠道显示「无限额度」。
	WalletBalance *float64   `json:"wallet_balance,omitempty"`
	Unlimited     bool       `json:"unlimited"`
	Unit          string     `json:"unit"`
	BalanceStatus string     `json:"balance_status"`
	BalanceReadAt *time.Time `json:"balance_read_at"`
	BalanceError  string     `json:"balance_error,omitempty"`
	Rate          *float64   `json:"rate"`
	RateStatus    string     `json:"rate_status,omitempty"`
	RateReadAt    *time.Time `json:"rate_read_at"`
	RateError     string     `json:"rate_error,omitempty"`
	LastSampledAt *time.Time `json:"last_sampled_at,omitempty"`
	AlertEnabled  bool       `json:"alert_enabled"`
}

// UpstreamCurrencyTotal is the balance sum of one currency unit.
type UpstreamCurrencyTotal struct {
	Unit     string  `json:"unit"`
	Total    float64 `json:"total"`
	Accounts int64   `json:"accounts"`
}

// UpstreamMonitorOverview is the header payload of the page. It is intentionally
// small and derives every number from the accounts table plus the two bounded
// history tables; no usage_logs scan is involved.
type UpstreamMonitorOverview struct {
	GeneratedAt    time.Time                `json:"generated_at"`
	TotalAccounts  int64                    `json:"total_accounts"`
	WithBalance    int64                    `json:"with_balance"`
	Healthy        int64                    `json:"healthy"`
	Pending        int64                    `json:"pending,omitempty"`
	Stale          int64                    `json:"stale"`
	Failed         int64                    `json:"failed"`
	Unsupported    int64                    `json:"unsupported"`
	// Exhausted 是余额读到了、且 <= 0（用尽或欠费）的账号数。它不计入 Healthy：
	// 探测成功了，但账号已经没钱，往往已经被自动停调，是最该被看见的一档。
	Exhausted      int64                    `json:"exhausted,omitempty"`
	RateKnown      int64                    `json:"rate_known"`
	RateChanges24h int64                    `json:"rate_changes_24h"`
	Currencies     []UpstreamCurrencyTotal  `json:"currencies"`
	Attention      []UpstreamMonitorAccount `json:"attention"`
	LastSampleAt   *time.Time               `json:"last_sample_at,omitempty"`
	Spend          []UpstreamSpendTotal     `json:"spend"`
	OpenAlerts     int64                    `json:"open_alerts"`
}

// UpstreamSpendTotal is balance-derived spend for one currency. "Spend" means
// the sampled balance dropped between two consecutive samples; top-ups are not
// counted, so the page labels the number as an estimate instead of pretending
// it is an invoice.
type UpstreamSpendTotal struct {
	Unit       string  `json:"unit"`
	Today      float64 `json:"today"`
	Last7Days  float64 `json:"last_7_days"`
	Last30Days float64 `json:"last_30_days"`
}

// UpstreamTrendPoint is one day of the daily rollup for one currency.
type UpstreamTrendPoint struct {
	Day          string   `json:"day"`
	Unit         string   `json:"unit"`
	Spend        float64  `json:"spend"`
	BalanceClose *float64 `json:"balance_close,omitempty"`
	Accounts     int64    `json:"accounts"`
}

// UpstreamAlertRule is the per-account alert configuration. No row means the
// account is not alerting at all.
type UpstreamAlertRule struct {
	AccountID  int64   `json:"account_id"`
	Threshold  float64 `json:"threshold"`
	Unit       string  `json:"unit"`
	RateMinPct float64 `json:"rate_min_pct"`
	// UsageMinPct alerts when the tightest quota window keeps less than this
	// percentage of its limit. Zero falls back to the built-in default.
	UsageMinPct float64 `json:"usage_min_pct"`
	// ExpireDays alerts when a subscription or key expires within this many
	// days. Zero falls back to the built-in default.
	ExpireDays int       `json:"expire_days"`
	Enabled    bool      `json:"enabled"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// UpstreamAlert is one recorded alert.
type UpstreamAlert struct {
	ID        int64      `json:"id"`
	AccountID int64      `json:"account_id"`
	Name      string     `json:"name"`
	Kind      string     `json:"kind"`
	Level     string     `json:"level"`
	Balance   *float64   `json:"balance,omitempty"`
	Threshold *float64   `json:"threshold,omitempty"`
	Unit      string     `json:"unit"`
	OldRate   *float64   `json:"old_rate,omitempty"`
	NewRate   *float64   `json:"new_rate,omitempty"`
	Message   string     `json:"message"`
	CreatedAt time.Time  `json:"created_at"`
	AckedAt   *time.Time `json:"acked_at,omitempty"`
}

// UpstreamAlertFilter queries recorded alerts. Acked is "", "open" or "acked".
type UpstreamAlertFilter struct {
	AccountID int64
	Kind      string
	Acked     string
	From      time.Time
	Page      int
	PageSize  int
}

// Alert kinds raised by the sampler. Balance and rate kinds came with the
// second batch; the usage kinds read the plan and expiry the probe stored.
const (
	UpstreamAlertKindBalanceDepleted = "balance_depleted"
	UpstreamAlertKindBalanceLow      = "balance_low"
	UpstreamAlertKindRateJump        = "rate_jump"
	UpstreamAlertKindQuotaLow        = "quota_low"
	UpstreamAlertKindExpiring        = "subscription_expiring"
)

// UpstreamUsageWindow is one quota window the upstream reported: daily,
// weekly, monthly, or a key rate-limit window such as 5h or 1d.
type UpstreamUsageWindow struct {
	Window       string     `json:"window"`
	Limit        float64    `json:"limit"`
	Used         float64    `json:"used"`
	Remaining    float64    `json:"remaining"`
	RemainingPct float64    `json:"remaining_pct"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
}

// UpstreamUsageSummary is the plan and quota projection of the balance
// snapshot. Unrestricted wallet accounts usually only carry Mode and
// KeyStatus; subscription and quota-limited keys add windows and an expiry.
type UpstreamUsageSummary struct {
	Mode            string                `json:"mode,omitempty"`
	KeyStatus       string                `json:"key_status,omitempty"`
	PlanName        string                `json:"plan_name,omitempty"`
	Unit            string                `json:"unit,omitempty"`
	Unlimited       bool                  `json:"unlimited"`
	Limit           *float64              `json:"limit,omitempty"`
	Used            *float64              `json:"used,omitempty"`
	Remaining       *float64              `json:"remaining,omitempty"`
	MinRemainingPct *float64              `json:"min_remaining_pct,omitempty"`
	Windows         []UpstreamUsageWindow `json:"windows,omitempty"`
	ExpiresAt       *time.Time            `json:"expires_at,omitempty"`
	ReceivedAt      *time.Time            `json:"received_at,omitempty"`
	Status          string                `json:"status,omitempty"`
}

// UpstreamMonitorPoint is one sampled balance value.
type UpstreamMonitorPoint struct {
	Balance   float64   `json:"balance"`
	Unit      string    `json:"unit"`
	SampledAt time.Time `json:"sampled_at"`
}

// UpstreamRateChange is one observed upstream billing-rate change.
type UpstreamRateChange struct {
	ID        int64     `json:"id"`
	AccountID int64     `json:"account_id"`
	Name      string    `json:"name"`
	OldRate   float64   `json:"old_rate"`
	NewRate   float64   `json:"new_rate"`
	ChangePct float64   `json:"change_pct"`
	ChangedAt time.Time `json:"changed_at"`
}

// UpstreamRateFilter queries the rate change history.
type UpstreamRateFilter struct {
	AccountID int64
	From      time.Time
	// MinPct drops moves smaller than this absolute percentage. Zero means all.
	MinPct   float64
	Page     int
	PageSize int
}

// UpstreamProbeSnapshot is the raw text projection read from accounts.extra.
type UpstreamProbeSnapshot struct {
	AccountID     int64
	BalanceStatus string
	BalanceText   string
	// BalanceScope identifies which balance field BalanceText came from:
	// "" / "remaining" for the key/account remaining quota, "wallet" when
	// falling back to wallet_balance (for example an unlimited New API key).
	BalanceScope string
	Unit         string
	RateText     string
	// BalanceJSON is the raw upstream_billing_probe.balance object. The probe
	// already parsed /v1/usage into it, so plan and quota state cost no extra
	// request; ParseUpstreamUsageSummary only reshapes it for readers.
	BalanceJSON string
	// Unlimited marks a balance the upstream declared without a finite quota
	// (unlimited / unrestricted key). It does not by itself stop sampling:
	// these keys often still carry a real wallet balance. It only tells the
	// sampler which negative values are quota placeholders (upstream -1)
	// instead of real overdrafts. |v| >= 1e11 is skipped for both, so the
	// NUMERIC(20,8) columns cannot overflow.
	Unlimited bool
	Usage     *UpstreamUsageSummary
}

// UpstreamMonitorState is the last value observed by the sampler. It keeps
// change detection to one indexed row per account instead of a lateral scan.
type UpstreamMonitorState struct {
	LastBalance  *float64
	LastUnit     string
	LastRate     *float64
	LastSampleAt *time.Time
}

// UpstreamSampleWrite is one change the sampler applies in a transaction.
type UpstreamSampleWrite struct {
	AccountID        int64
	HasBalance       bool
	Balance          float64
	Unit             string
	BalanceStateUnit string
	SampledAt        *time.Time
	HasRate          bool
	Rate             float64
	PreviousRate     *float64
	RateChanged      bool
	// Spend is the balance drop since the previous sample, in the sample unit.
	// A top-up or a currency change leaves it at zero.
	Spend float64
}

// UpstreamMonitorSampleResult reports what one sampling cycle did.
type UpstreamMonitorSampleResult struct {
	Scanned     int `json:"scanned"`
	Sampled     int `json:"sampled"`
	RateChanges int `json:"rate_changes"`
	Alerts      int `json:"alerts"`
}

// UpstreamMonitorRepository is the read/write boundary.
type UpstreamMonitorRepository interface {
	ListAccounts(ctx context.Context, filter UpstreamMonitorFilter) ([]UpstreamMonitorAccount, int64, error)
	Overview(ctx context.Context, now time.Time) (UpstreamMonitorOverview, error)
	BalanceHistory(ctx context.Context, accountID int64, from time.Time) ([]UpstreamMonitorPoint, error)
	RateChanges(ctx context.Context, filter UpstreamRateFilter) ([]UpstreamRateChange, int64, error)
	ListProbeSnapshots(ctx context.Context) ([]UpstreamProbeSnapshot, error)
	LoadSampleStates(ctx context.Context) (map[int64]UpstreamMonitorState, error)
	ApplySamples(ctx context.Context, writes []UpstreamSampleWrite, pruneSamplesBefore, pruneRatesBefore, pruneDailyBefore time.Time) error

	// Second batch: spend rollups and alerts.
	SpendTotals(ctx context.Context, today time.Time) ([]UpstreamSpendTotal, error)
	OpenAlertCount(ctx context.Context, since time.Time) (int64, error)
	Trend(ctx context.Context, from time.Time) ([]UpstreamTrendPoint, error)
	LoadAlertRules(ctx context.Context) (map[int64]UpstreamAlertRule, error)
	UpsertAlertRule(ctx context.Context, rule UpstreamAlertRule) (UpstreamAlertRule, error)
	DeleteAlertRule(ctx context.Context, accountID int64) error
	RecordAlerts(ctx context.Context, alerts []UpstreamAlert, cooldownSince time.Time) (int, error)
	Alerts(ctx context.Context, filter UpstreamAlertFilter) ([]UpstreamAlert, int64, error)
	AckAlert(ctx context.Context, id int64) error
	ListAccountsForExport(ctx context.Context, filter UpstreamMonitorFilter, limit int) ([]UpstreamMonitorAccount, error)
}

// UpstreamMonitorService serves the operations center page and runs the sampler.
type UpstreamMonitorService struct {
	repo       UpstreamMonitorRepository
	lockCache  LeaderLockCache
	db         *sql.DB
	instanceID string

	// ponytail: retries are process-local and bounded to one alert per account/kind;
	// durable retries across leader changes would need an outbox.
	sampleMu      sync.Mutex
	pendingAlerts map[string]UpstreamAlert

	// lifecycleMu guards the sampler goroutine handle so Start is idempotent and
	// Stop can wait for the loop to drain (same shape as PluginManager).
	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
}

func NewUpstreamMonitorService(repo UpstreamMonitorRepository) *UpstreamMonitorService {
	return &UpstreamMonitorService{repo: repo, instanceID: uuid.NewString()}
}

// publishAlerts logs newly recorded alerts. The fork routed them through its
// NotificationHub, which this baseline does not have; the baseline logger is the
// only sink available, so alerts stay in the log instead of being pushed.
func (s *UpstreamMonitorService) publishAlerts(ctx context.Context, alerts []UpstreamAlert) {
	if s == nil || len(alerts) == 0 {
		return
	}
	for _, alert := range alerts {
		slog.Warn("upstream_monitor_alert",
			"account_id", alert.AccountID,
			"account_name", alert.Name,
			"kind", alert.Kind,
			"level", alert.Level,
			"message", alert.Message,
		)
	}
}

// SetLeaderLock injects cross-instance coordination. Without it the sampler
// still runs, which keeps local development and single-instance setups working.
func (s *UpstreamMonitorService) SetLeaderLock(lockCache LeaderLockCache, db *sql.DB) {
	if s == nil {
		return
	}
	s.lockCache = lockCache
	s.db = db
}

func (s *UpstreamMonitorService) List(ctx context.Context, filter UpstreamMonitorFilter) ([]UpstreamMonitorAccount, int64, error) {
	filter = normalizeUpstreamMonitorFilter(filter)
	rows, total, err := s.repo.ListAccounts(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	for i := range rows {
		rows[i].finalize(now)
	}
	return rows, total, nil
}

func (s *UpstreamMonitorService) Overview(ctx context.Context) (UpstreamMonitorOverview, error) {
	overview, err := s.repo.Overview(ctx, time.Now().UTC())
	if err != nil {
		return UpstreamMonitorOverview{}, err
	}
	now := time.Now().UTC()
	for i := range overview.Attention {
		overview.Attention[i].finalize(now)
	}
	if overview.Currencies == nil {
		overview.Currencies = []UpstreamCurrencyTotal{}
	}
	if overview.Attention == nil {
		overview.Attention = []UpstreamMonitorAccount{}
	}
	spend, err := s.repo.SpendTotals(ctx, now)
	if err != nil {
		return UpstreamMonitorOverview{}, err
	}
	if spend == nil {
		spend = []UpstreamSpendTotal{}
	}
	overview.Spend = spend
	openAlerts, err := s.repo.OpenAlertCount(ctx, now.Add(-upstreamMonitorAlertRetention))
	if err != nil {
		return UpstreamMonitorOverview{}, err
	}
	overview.OpenAlerts = openAlerts
	return overview, nil
}

func (s *UpstreamMonitorService) History(ctx context.Context, accountID int64, from time.Time) ([]UpstreamMonitorPoint, error) {
	if accountID <= 0 {
		return []UpstreamMonitorPoint{}, nil
	}
	now := time.Now().UTC()
	if from.IsZero() {
		from = now.Add(-upstreamMonitorDefaultHistory)
	}
	if from.Before(now.Add(-upstreamMonitorMaxHistory)) {
		from = now.Add(-upstreamMonitorMaxHistory)
	}
	points, err := s.repo.BalanceHistory(ctx, accountID, from)
	if err != nil {
		return nil, err
	}
	return downsampleUpstreamPoints(points, upstreamMonitorMaxHistoryPoints), nil
}

func (s *UpstreamMonitorService) RateChanges(ctx context.Context, filter UpstreamRateFilter) ([]UpstreamRateChange, int64, error) {
	now := time.Now().UTC()
	// handler 允许 days≤90，且 retention 就是 90 天。旧逻辑把「越界」回落到
	// 7 天，会让 days=90 静默只剩 7 天；这里改成钳到 retention 上界，只在
	// From 为空时才用 7 天默认。
	if filter.From.IsZero() {
		filter.From = now.Add(-upstreamMonitorDefaultHistory)
	} else if window := now.Add(-upstreamMonitorRateRetention); filter.From.Before(window) {
		filter.From = window
	}
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 {
		filter.PageSize = 20
	}
	if filter.PageSize > upstreamMonitorMaxPageSize {
		filter.PageSize = upstreamMonitorMaxPageSize
	}
	if filter.MinPct < 0 {
		filter.MinPct = 0
	}
	if filter.MinPct > 100 {
		filter.MinPct = 100
	}
	return s.repo.RateChanges(ctx, filter)
}

// SampleNow collects one bounded snapshot pass. It reads only accounts.extra,
// so it adds no upstream requests and no usage_logs work.
func (s *UpstreamMonitorService) SampleNow(ctx context.Context) (UpstreamMonitorSampleResult, error) {
	s.sampleMu.Lock()
	defer s.sampleMu.Unlock()

	var result UpstreamMonitorSampleResult
	snapshots, err := s.repo.ListProbeSnapshots(ctx)
	if err != nil {
		return result, err
	}
	result.Scanned = len(snapshots)
	if len(snapshots) == 0 && len(s.pendingAlerts) == 0 {
		return result, nil
	}
	states, err := s.repo.LoadSampleStates(ctx)
	if err != nil {
		return result, err
	}
	now := time.Now().UTC()
	writes := buildUpstreamSampleWrites(snapshots, states, now)
	if len(writes) == 0 && len(s.pendingAlerts) == 0 {
		return result, nil
	}
	for _, write := range writes {
		if write.SampledAt != nil {
			result.Sampled++
		}
		if write.RateChanged {
			result.RateChanges++
		}
	}
	rules, err := s.repo.LoadAlertRules(ctx)
	if err != nil {
		return result, err
	}
	alerts := buildUpstreamAlerts(writes, rules)
	alerts = append(alerts, buildUpstreamUsageAlerts(snapshots, rules, now)...)
	cooldownSince := now.Add(-upstreamMonitorAlertCooldown)
	accounts := make(map[int64]bool, len(snapshots))
	for _, snapshot := range snapshots {
		accounts[snapshot.AccountID] = true
	}
	for key, alert := range s.pendingAlerts {
		if !accounts[alert.AccountID] {
			delete(s.pendingAlerts, key)
		}
	}
	if s.pendingAlerts == nil {
		s.pendingAlerts = make(map[string]UpstreamAlert)
	}
	for _, alert := range alerts {
		key := fmt.Sprintf("%d:%s", alert.AccountID, alert.Kind)
		if _, pending := s.pendingAlerts[key]; !pending {
			s.pendingAlerts[key] = alert
		}
	}
	alerts = alerts[:0]
	for _, alert := range s.pendingAlerts {
		// A successful retry starts the same six-hour cooldown as a fresh alert.
		alert.CreatedAt = now
		alerts = append(alerts, alert)
	}
	var recordErr error
	if len(alerts) > 0 {
		var recorded int
		recorded, recordErr = s.repo.RecordAlerts(ctx, alerts, cooldownSince)
		if recordErr == nil {
			result.Alerts = recorded
			s.pendingAlerts = nil
			s.publishAlerts(ctx, alerts)
		}
	}
	err = s.repo.ApplySamples(
		ctx,
		writes,
		now.Add(-upstreamMonitorSampleRetention),
		now.Add(-upstreamMonitorRateRetention),
		now.Add(-upstreamMonitorDailyRetention),
	)
	return result, errors.Join(recordErr, err)
}

// Start runs the sampler until ctx is cancelled. Leadership is re-contested on
// every cycle so several gateway instances can share one database safely.
//
// Start is idempotent: a second call is a no-op, matching PluginManager.Start.
// Stop cancels the loop and waits for it to drain, so cleanup ordering stays
// deterministic (the loop is drained before the DB/Redis handles close).
func (s *UpstreamMonitorService) Start(ctx context.Context) {
	if s == nil || s.repo == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.lifecycleMu.Lock()
	if s.cancel != nil {
		s.lifecycleMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done
	s.lifecycleMu.Unlock()

	go func() {
		defer close(done)
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-loopCtx.Done():
			return
		case <-timer.C:
			s.runOnce(loopCtx)
		}
		ticker := time.NewTicker(upstreamMonitorSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				s.runOnce(loopCtx)
			}
		}
	}()
}

// Stop cancels the sampler loop and blocks until it returns. It is safe to call
// on a never-started service and safe to call twice.
func (s *UpstreamMonitorService) Stop() {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *UpstreamMonitorService) runOnce(ctx context.Context) {
	release, ok := tryAcquireSingletonLeaderLock(ctx, s.lockCache, s.db, upstreamMonitorLeaderLockKey, s.instanceID, upstreamMonitorLeaderLockTTL)
	if !ok {
		return
	}
	defer release()

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	result, err := s.SampleNow(runCtx)
	if err != nil {
		slog.Warn("upstream_monitor_sample_failed", "error", err)
		return
	}
	if result.Sampled > 0 || result.RateChanges > 0 {
		slog.Info("upstream_monitor_sampled", "scanned", result.Scanned, "samples", result.Sampled, "rate_changes", result.RateChanges)
	}
}

// Trend returns the daily rollup for the last N days (7, 14 or 30).
func (s *UpstreamMonitorService) Trend(ctx context.Context, days int) ([]UpstreamTrendPoint, error) {
	if days <= 0 {
		days = 7
	}
	if days > 30 {
		days = 30
	}
	from := beginOfUpstreamBeijingDay(time.Now().UTC()).AddDate(0, 0, -(days - 1))
	points, err := s.repo.Trend(ctx, from)
	if err != nil {
		return nil, err
	}
	if points == nil {
		points = []UpstreamTrendPoint{}
	}
	return points, nil
}

// AlertRules returns every per-account rule. The page merges it with the account
// list client-side; the sampler uses the same map.
func (s *UpstreamMonitorService) AlertRules(ctx context.Context) (map[int64]UpstreamAlertRule, error) {
	return s.repo.LoadAlertRules(ctx)
}

// SaveAlertRule creates or updates one account rule.
func (s *UpstreamMonitorService) SaveAlertRule(ctx context.Context, rule UpstreamAlertRule) (UpstreamAlertRule, error) {
	if rule.AccountID <= 0 {
		return UpstreamAlertRule{}, fmt.Errorf("invalid account id")
	}
	if rule.Threshold < 0 {
		rule.Threshold = 0
	}
	if rule.RateMinPct < 0 {
		rule.RateMinPct = 0
	}
	if rule.RateMinPct > 100 {
		rule.RateMinPct = 100
	}
	if rule.UsageMinPct < 0 {
		rule.UsageMinPct = 0
	}
	if rule.UsageMinPct > 100 {
		rule.UsageMinPct = 100
	}
	if rule.ExpireDays < 0 {
		rule.ExpireDays = 0
	}
	if rule.ExpireDays > 365 {
		rule.ExpireDays = 365
	}
	rule.Unit = strings.TrimSpace(rule.Unit)
	if len(rule.Unit) > 16 {
		rule.Unit = rule.Unit[:16]
	}
	return s.repo.UpsertAlertRule(ctx, rule)
}

func (s *UpstreamMonitorService) DeleteAlertRule(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return fmt.Errorf("invalid account id")
	}
	return s.repo.DeleteAlertRule(ctx, accountID)
}

func (s *UpstreamMonitorService) Alerts(ctx context.Context, filter UpstreamAlertFilter) ([]UpstreamAlert, int64, error) {
	filter = normalizeUpstreamAlertFilter(filter)
	return s.repo.Alerts(ctx, filter)
}

func (s *UpstreamMonitorService) AckAlert(ctx context.Context, id int64) error {
	if id <= 0 {
		return fmt.Errorf("invalid alert id")
	}
	return s.repo.AckAlert(ctx, id)
}

// ExportAccounts returns the filtered rows for CSV export. The limit keeps one
// click from turning into an unbounded query.
func (s *UpstreamMonitorService) ExportAccounts(ctx context.Context, filter UpstreamMonitorFilter, limit int) ([]UpstreamMonitorAccount, error) {
	filter = normalizeUpstreamMonitorFilter(filter)
	if limit <= 0 || limit > upstreamMonitorExportMaxRows {
		limit = upstreamMonitorExportMaxRows
	}
	rows, err := s.repo.ListAccountsForExport(ctx, filter, limit)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	for i := range rows {
		rows[i].finalize(now)
	}
	return rows, nil
}

func normalizeUpstreamMonitorFilter(filter UpstreamMonitorFilter) UpstreamMonitorFilter {
	filter.Platform = strings.TrimSpace(filter.Platform)
	filter.AccountType = strings.TrimSpace(filter.AccountType)
	filter.AccountStatus = strings.TrimSpace(filter.AccountStatus)
	filter.Search = strings.TrimSpace(filter.Search)
	if len(filter.Search) > 100 {
		filter.Search = filter.Search[:100]
	}
	switch strings.TrimSpace(filter.BalanceStatus) {
	case "", "all":
		filter.BalanceStatus = ""
	case UpstreamBalanceStatusOK, UpstreamBalanceStatusUnlimited, UpstreamBalanceStatusPending,
		UpstreamBalanceStatusStale, UpstreamBalanceStatusFailed, UpstreamBalanceStatusUnsupported,
		UpstreamBalanceStatusUnknown, UpstreamBalanceStatusExhausted, UpstreamBalanceStatusDisabled:
		filter.BalanceStatus = strings.TrimSpace(filter.BalanceStatus)
	default:
		filter.BalanceStatus = ""
	}
	switch strings.TrimSpace(filter.Sort) {
	case "balance_asc", "balance_desc", "name":
		filter.Sort = strings.TrimSpace(filter.Sort)
	default:
		filter.Sort = "name"
	}
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 {
		filter.PageSize = 20
	}
	if filter.PageSize > upstreamMonitorMaxPageSize {
		filter.PageSize = upstreamMonitorMaxPageSize
	}
	return filter
}

// finalize converts the stored "ok" into "stale" once its freshness window has
// elapsed, so the page shows the same status the account list shows. Unlimited
// rows (no finite balance, only used amount) age the same way: their used figure
// must not look current forever. Exhausted rows age too: "余额已用尽" is a reading
// from a moment in time, not a permanent fact, and the account may have been
// topped up since.
func (a *UpstreamMonitorAccount) finalize(now time.Time) {
	if a.BalanceStatus == "" {
		a.BalanceStatus = UpstreamBalanceStatusUnknown
	}
	switch a.BalanceStatus {
	case UpstreamBalanceStatusOK, UpstreamBalanceStatusUnlimited, UpstreamBalanceStatusExhausted:
		if a.BalanceFreshTo != nil && now.After(*a.BalanceFreshTo) {
			a.BalanceStatus = UpstreamBalanceStatusStale
		}
	}
}

// buildUpstreamSampleWrites is pure so the change detection can be unit tested
// without a database. A sample is written when the balance changed, when the
// currency changed, or when the previous sample is older than the refresh
// window; a rate row is written only for a real value change.
func buildUpstreamSampleWrites(snapshots []UpstreamProbeSnapshot, states map[int64]UpstreamMonitorState, now time.Time) []UpstreamSampleWrite {
	writes := make([]UpstreamSampleWrite, 0, len(snapshots))
	for _, snapshot := range snapshots {
		balance, balanceOK := ParseUpstreamMonitorNumber(snapshot.BalanceText)
		// 不限额标记（unlimited / unrestricted）只说明上游没有有限配额，不代表
		// 余额没有数值：这类 Key 往往仍有真实钱包余额，必须照常采样，否则趋势与
		// balance_low / balance_depleted 告警永远为空。
		//
		// 只有两类数值不能写：绝对值达到 1e11 会撑爆 NUMERIC(20,8)；不限额 Key
		// 用负值表达「无配额」（上游 remaining=-1），这类负数不是金额。0 一律
		// 照常采样——buildUpstreamAlerts 以 balance <= 0 判 balance_depleted，
		// 余额真的用尽必须能告警；非 unlimited 的负值也照常采样，真实透支同样
		// 要告警（宁可误报 depleted，也不漏报）。
		if balanceOK {
			switch {
			case math.Abs(balance) >= upstreamBalanceProbeMaxNumeric:
				balanceOK = false
			case balance < 0 && snapshot.Unlimited:
				balanceOK = false
			}
		}
		if snapshot.BalanceStatus == UpstreamBalanceStatusFailed ||
			snapshot.BalanceStatus == UpstreamBalanceStatusUnsupported ||
			snapshot.BalanceStatus == UpstreamBalanceStatusPending ||
			snapshot.BalanceStatus == UpstreamBalanceStatusUnknown ||
			snapshot.BalanceStatus == UpstreamBalanceStatusDisabled {
			// unknown / disabled 没有可信金额可采（哨兵不是余额，没开探测压根没读），
			// 采进去会让趋势与告警拿一个假数字当余额。
			balanceOK = false
		}
		rate, rateOK := ParseUpstreamMonitorNumber(snapshot.RateText)
		if !balanceOK && !rateOK {
			continue
		}
		state, hasState := states[snapshot.AccountID]
		unit := strings.TrimSpace(snapshot.Unit)
		write := UpstreamSampleWrite{AccountID: snapshot.AccountID}

		if balanceOK {
			stateUnit := upstreamMonitorStateUnit(unit, snapshot.BalanceScope)
			write.HasBalance = true
			write.Balance = balance
			write.Unit = unit
			write.BalanceStateUnit = stateUnit
			needsSample := !hasState ||
				state.LastBalance == nil ||
				state.LastUnit != stateUnit ||
				!upstreamMonitorSameNumber(*state.LastBalance, balance) ||
				state.LastSampleAt == nil ||
				now.Sub(*state.LastSampleAt) >= upstreamMonitorSampleMaxAge
			if needsSample {
				sampledAt := now
				write.SampledAt = &sampledAt
				if hasState && state.LastBalance != nil && state.LastUnit == stateUnit && *state.LastBalance > balance {
					write.Spend = *state.LastBalance - balance
				}
			}
		}

		if rateOK {
			write.HasRate = true
			write.Rate = rate
			if hasState && state.LastRate != nil && !upstreamMonitorSameNumber(*state.LastRate, rate) {
				previous := *state.LastRate
				write.PreviousRate = &previous
				write.RateChanged = true
			}
		}

		if write.SampledAt != nil || write.RateChanged || (write.HasRate && !hasState) {
			writes = append(writes, write)
		}
	}
	return writes
}

func upstreamMonitorStateUnit(unit, scope string) string {
	if strings.TrimSpace(scope) != "wallet" {
		return unit
	}
	const suffix = "|w"
	if len(unit) > 16-len(suffix) {
		unit = unit[:16-len(suffix)]
	}
	return unit + suffix
}

func ParseUpstreamMonitorNumber(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func upstreamMonitorSameNumber(a, b float64) bool {
	return math.Abs(a-b) < 0.0000005
}

func ParseUpstreamSnapshotTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		value := parsed.UTC()
		return &value
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		value := parsed.UTC()
		return &value
	}
	return nil
}

func downsampleUpstreamPoints(points []UpstreamMonitorPoint, limit int) []UpstreamMonitorPoint {
	if limit <= 2 || len(points) <= limit {
		return points
	}
	out := make([]UpstreamMonitorPoint, 0, limit)
	step := float64(len(points)) / float64(limit)
	for i := 0; i < limit; i++ {
		index := int(float64(i) * step)
		if index >= len(points) {
			index = len(points) - 1
		}
		out = append(out, points[index])
	}
	last := points[len(points)-1]
	if out[len(out)-1].SampledAt != last.SampledAt {
		out = append(out, last)
	}
	return out
}

func normalizeUpstreamAlertFilter(filter UpstreamAlertFilter) UpstreamAlertFilter {
	switch strings.TrimSpace(filter.Acked) {
	case "open", "acked":
		filter.Acked = strings.TrimSpace(filter.Acked)
	default:
		filter.Acked = ""
	}
	switch strings.TrimSpace(filter.Kind) {
	case "balance_low", "balance_depleted", "rate_jump", "quota_low", "subscription_expiring":
		filter.Kind = strings.TrimSpace(filter.Kind)
	default:
		filter.Kind = ""
	}
	// handler 允许 days≤90。旧逻辑把越界请求回落到 7 天，days=90 会被静默
	// 截断；这里钳到 retention 上界，只有 From 为空才用 7 天默认。
	now := time.Now().UTC()
	if filter.From.IsZero() {
		filter.From = now.Add(-upstreamMonitorDefaultHistory)
	} else if window := now.Add(-upstreamMonitorAlertRetention); filter.From.Before(window) {
		filter.From = window
	}
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 {
		filter.PageSize = 20
	}
	if filter.PageSize > upstreamMonitorMaxPageSize {
		filter.PageSize = upstreamMonitorMaxPageSize
	}
	return filter
}

// buildUpstreamAlerts is pure so the low-balance and rate-jump rules can be
// unit tested without a database. Cooldown and de-duplication live in the
// repository, which keeps one alert per account and kind per cooling window.
func buildUpstreamAlerts(writes []UpstreamSampleWrite, rules map[int64]UpstreamAlertRule) []UpstreamAlert {
	alerts := make([]UpstreamAlert, 0, 4)
	now := time.Now().UTC()
	for _, write := range writes {
		rule, hasRule := rules[write.AccountID]
		if write.SampledAt != nil && write.HasBalance && hasRule && rule.Enabled {
			if rule.Unit == "" || rule.Unit == write.Unit {
				balance := write.Balance
				threshold := rule.Threshold
				switch {
				case balance <= 0:
					alerts = append(alerts, UpstreamAlert{
						AccountID: write.AccountID,
						Kind:      "balance_depleted",
						Level:     "critical",
						Balance:   &balance,
						Threshold: &threshold,
						Unit:      write.Unit,
						Message:   fmt.Sprintf("余额已归零（%s）", formatUpstreamAlertMoney(balance, write.Unit)),
						CreatedAt: now,
					})
				case balance < threshold:
					alerts = append(alerts, UpstreamAlert{
						AccountID: write.AccountID,
						Kind:      "balance_low",
						Level:     "warning",
						Balance:   &balance,
						Threshold: &threshold,
						Unit:      write.Unit,
						Message: fmt.Sprintf("余额 %s 低于阈值 %s",
							formatUpstreamAlertMoney(balance, write.Unit),
							formatUpstreamAlertMoney(threshold, rule.Unit)),
						CreatedAt: now,
					})
				}
			}
		}
		if write.RateChanged && write.PreviousRate != nil && *write.PreviousRate > 0 {
			minPct := upstreamMonitorRateAlertMinPct
			if hasRule && rule.RateMinPct > 0 {
				minPct = rule.RateMinPct
			}
			pct := UpstreamRateChangePct(*write.PreviousRate, write.Rate)
			if math.Abs(pct) >= minPct {
				oldRate := *write.PreviousRate
				newRate := write.Rate
				alerts = append(alerts, UpstreamAlert{
					AccountID: write.AccountID,
					Kind:      "rate_jump",
					Level:     "warning",
					OldRate:   &oldRate,
					NewRate:   &newRate,
					Message: fmt.Sprintf("上游倍率 ×%s → ×%s（%+.1f%%）",
						strconv.FormatFloat(oldRate, 'f', 4, 64),
						strconv.FormatFloat(newRate, 'f', 4, 64),
						pct),
					CreatedAt: now,
				})
			}
		}
	}
	return alerts
}

// ParseUpstreamUsageSummary reshapes the stored balance snapshot into the
// plan and quota view the operations center renders. It returns nil when the
// upstream reported neither a plan, a quota window nor an expiry, so plain
// wallet accounts keep an empty usage section instead of a row of dashes.
func ParseUpstreamUsageSummary(raw string) *UpstreamUsageSummary {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var stored struct {
		Status     string `json:"status"`
		ReceivedAt string `json:"received_at"`
		Data       struct {
			Mode       string   `json:"mode"`
			KeyStatus  string   `json:"key_status"`
			PlanName   string   `json:"plan_name"`
			Unit       string   `json:"unit"`
			Unlimited  bool     `json:"unlimited"`
			Remaining  *float64 `json:"remaining"`
			QuotaLimit *float64 `json:"quota_limit"`
			QuotaUsed  *float64 `json:"quota_used"`
			ExpiresAt  string   `json:"expires_at"`
			Windows    []struct {
				Window  string   `json:"window"`
				Limit   float64  `json:"limit"`
				Used    *float64 `json:"used"`
				ResetAt string   `json:"reset_at"`
			} `json:"windows"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil
	}
	if stored.Status != UpstreamBillingProbeStatusOK &&
		stored.Status != UpstreamBillingProbeStatusUnlimited &&
		stored.Status != UpstreamBillingProbeStatusExhausted {
		// Preserve the previously observed plan_name across non-ok snapshots
		// (failed/pending/unsupported/stale/unknown/disabled) so the operations
		// table keeps showing the token/plan label without exposing stale quota
		// windows. buildUpstreamUsageAlerts only alerts on status == "ok".
		if planName := strings.TrimSpace(stored.Data.PlanName); planName != "" {
			return &UpstreamUsageSummary{
				PlanName:   planName,
				Unit:       strings.TrimSpace(stored.Data.Unit),
				Status:     stored.Status,
				ReceivedAt: ParseUpstreamSnapshotTime(stored.ReceivedAt),
			}
		}
		return nil
	}
	summary := &UpstreamUsageSummary{
		Mode:       strings.TrimSpace(stored.Data.Mode),
		KeyStatus:  strings.TrimSpace(stored.Data.KeyStatus),
		PlanName:   strings.TrimSpace(stored.Data.PlanName),
		Unit:       strings.TrimSpace(stored.Data.Unit),
		Unlimited:  stored.Data.Unlimited,
		Limit:      finiteUpstreamMonitorFloat(stored.Data.QuotaLimit),
		Used:       finiteUpstreamMonitorFloat(stored.Data.QuotaUsed),
		Remaining:  finiteUpstreamMonitorFloat(stored.Data.Remaining),
		ExpiresAt:  ParseUpstreamSnapshotTime(stored.Data.ExpiresAt),
		Status:     stored.Status,
		ReceivedAt: ParseUpstreamSnapshotTime(stored.ReceivedAt),
	}
	if len(stored.Data.Windows) > 0 {
		summary.Windows = make([]UpstreamUsageWindow, 0, len(stored.Data.Windows))
	}
	for _, window := range stored.Data.Windows {
		name := strings.TrimSpace(window.Window)
		if name == "" || window.Limit <= 0 || math.IsNaN(window.Limit) || math.IsInf(window.Limit, 0) {
			continue
		}
		used := 0.0
		if window.Used != nil && !math.IsNaN(*window.Used) && !math.IsInf(*window.Used, 0) {
			used = *window.Used
		}
		remaining := window.Limit - used
		if remaining < 0 {
			remaining = 0
		}
		entry := UpstreamUsageWindow{
			Window:       name,
			Limit:        window.Limit,
			Used:         used,
			Remaining:    remaining,
			RemainingPct: remaining / window.Limit * 100,
		}
		if reset := ParseUpstreamSnapshotTime(window.ResetAt); reset != nil {
			entry.ResetAt = reset
		}
		summary.Windows = append(summary.Windows, entry)
		if summary.MinRemainingPct == nil || entry.RemainingPct < *summary.MinRemainingPct {
			value := entry.RemainingPct
			summary.MinRemainingPct = &value
		}
	}
	// Quota-limited keys report one window at the top level instead of a list.
	if summary.MinRemainingPct == nil && summary.Limit != nil && *summary.Limit > 0 {
		if summary.Used != nil {
			// 透支原样保留：remaining 变负数时页面要能显示「-$3.20」，clamp 到 0
			// 会把「欠费」显示成「剩 0」，与「已因余额停调」自相矛盾。百分比仍钳
			// 到 0，因为负的剩余百分比没有可读含义。
			remaining := *summary.Limit - *summary.Used
			pct := 0.0
			if remaining > 0 {
				pct = remaining / *summary.Limit * 100
			}
			summary.Remaining = &remaining
			summary.MinRemainingPct = &pct
		} else if summary.Remaining != nil {
			pct := 0.0
			if *summary.Remaining > 0 {
				pct = *summary.Remaining / *summary.Limit * 100
			}
			summary.MinRemainingPct = &pct
		}
	}
	if summary.Mode == "" && summary.PlanName == "" && len(summary.Windows) == 0 &&
		summary.ExpiresAt == nil && summary.Limit == nil {
		return nil
	}
	return summary
}

// TightestUpstreamUsageWindow returns the window with the least headroom, the
// one an operator has to act on first.
func TightestUpstreamUsageWindow(usage *UpstreamUsageSummary) *UpstreamUsageWindow {
	if usage == nil || len(usage.Windows) == 0 {
		return nil
	}
	tightest := &usage.Windows[0]
	for index := 1; index < len(usage.Windows); index++ {
		if usage.Windows[index].RemainingPct < tightest.RemainingPct {
			tightest = &usage.Windows[index]
		}
	}
	return tightest
}

func finiteUpstreamMonitorFloat(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	copied := *value
	return &copied
}

// UpstreamUsageWindowLabel renders the upstream window token for operators.
func UpstreamUsageWindowLabel(window string) string {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "daily", "day", "1d":
		return "日额度"
	case "weekly", "week", "7d":
		return "周额度"
	case "monthly", "month", "30d":
		return "月额度"
	case "5h":
		return "5 小时额度"
	case "":
		return "额度"
	default:
		return window + " 额度"
	}
}

// buildUpstreamUsageAlerts raises quota and expiry alerts from the snapshots
// the probe already stored. Nothing here calls an upstream: a snapshot older
// than a day is ignored so a paused probe cannot keep paging.
func buildUpstreamUsageAlerts(snapshots []UpstreamProbeSnapshot, rules map[int64]UpstreamAlertRule, now time.Time) []UpstreamAlert {
	alerts := make([]UpstreamAlert, 0, 4)
	for _, snapshot := range snapshots {
		usage := snapshot.Usage
		if usage == nil || usage.Status != UpstreamBillingProbeStatusOK {
			continue
		}
		if usage.ReceivedAt == nil || now.Sub(*usage.ReceivedAt) > upstreamMonitorUsageAlertMaxAge {
			continue
		}
		rule, hasRule := rules[snapshot.AccountID]
		if !hasRule || !rule.Enabled {
			continue
		}
		minPct := upstreamMonitorUsageAlertMinPct
		if rule.UsageMinPct > 0 {
			minPct = rule.UsageMinPct
		}
		// 不限额的 Key 没有可用配额，quota_low 只会是误报；到期告警与
		// 是否限额无关，仍会继续判断。
		if !usage.Unlimited {
			if window := TightestUpstreamUsageWindow(usage); window != nil && window.RemainingPct < minPct {
				level := "warning"
				if window.RemainingPct <= 5 {
					level = "critical"
				}
				alerts = append(alerts, UpstreamAlert{
					AccountID: snapshot.AccountID,
					Kind:      UpstreamAlertKindQuotaLow,
					Level:     level,
					Unit:      usage.Unit,
					Message: fmt.Sprintf("%s剩余 %.1f%%（%s / %s）",
						UpstreamUsageWindowLabel(window.Window),
						window.RemainingPct,
						formatUpstreamAlertMoney(window.Remaining, usage.Unit),
						formatUpstreamAlertMoney(window.Limit, usage.Unit)),
					CreatedAt: now,
				})
			}
		}
		if usage.ExpiresAt == nil {
			continue
		}
		expireDays := upstreamMonitorExpireAlertDays
		if rule.ExpireDays > 0 {
			expireDays = rule.ExpireDays
		}
		left := usage.ExpiresAt.Sub(now)
		if left > time.Duration(expireDays)*24*time.Hour {
			continue
		}
		expiresAt := usage.ExpiresAt.In(UpstreamMonitorBeijingZone).Format("2006-01-02 15:04")
		message := fmt.Sprintf("订阅或密钥将于 %s 到期（还剩 %d 天）", expiresAt, int(math.Ceil(left.Hours()/24)))
		level := "warning"
		switch {
		case left <= 0:
			level = "critical"
			message = fmt.Sprintf("订阅或密钥已到期（%s）", expiresAt)
		case left <= 48*time.Hour:
			level = "critical"
		}
		alerts = append(alerts, UpstreamAlert{
			AccountID: snapshot.AccountID,
			Kind:      UpstreamAlertKindExpiring,
			Level:     level,
			Unit:      usage.Unit,
			Message:   message,
			CreatedAt: now,
		})
	}
	return alerts
}

// UpstreamRateChangePct reports the relative move between two rates.
func UpstreamRateChangePct(oldRate, newRate float64) float64 {
	if oldRate == 0 {
		return 0
	}
	return (newRate - oldRate) / oldRate * 100
}

func formatUpstreamAlertMoney(value float64, unit string) string {
	text := strconv.FormatFloat(math.Round(value*10000)/10000, 'f', -1, 64)
	if unit == "" {
		return text
	}
	return text + " " + unit
}

// beginOfUpstreamBeijingDay returns local midnight in the fixed +08:00 zone.
func beginOfUpstreamBeijingDay(t time.Time) time.Time {
	local := t.In(UpstreamMonitorBeijingZone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, UpstreamMonitorBeijingZone)
}

// UpstreamBeijingDay formats a sample time as the rollup day key.
func UpstreamBeijingDay(t time.Time) string {
	return t.In(UpstreamMonitorBeijingZone).Format("2006-01-02")
}
