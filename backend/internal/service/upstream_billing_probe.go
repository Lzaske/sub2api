package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const (
	// These values live in accounts.extra so PR2 does not require a schema migration.
	UpstreamBillingProbeExtraKey            = "upstream_billing_probe"
	UpstreamBillingProbeEnabledExtraKey     = "upstream_billing_probe_enabled"
	UpstreamBillingRateSyncEnabledExtraKey  = "upstream_billing_rate_sync_enabled"
	UpstreamBillingGroupSyncEnabledExtraKey = "upstream_billing_group_sync_enabled"

	upstreamBillingProbeDefaultIntervalMinutes = 30
	upstreamBillingProbeMinIntervalMinutes     = 5
	upstreamBillingProbeMaxIntervalMinutes     = 24 * 60
	upstreamBillingProbeCycleInterval          = time.Minute
	upstreamBillingProbeRequestTimeout         = 10 * time.Second
	upstreamBillingProbeMaxBodyBytes           = 64 * 1024
	upstreamBillingProbeEndpointPath           = "/v1/sub2api/billing"
	upstreamBillingProbeMaxPerCycle            = 20
	upstreamBillingProbeConcurrency            = 4
	upstreamBillingProbeMaxDelay               = 24 * time.Hour
	// unsupported 账号的重探间隔倍数：上游不是 sub2api 中转就不会突然长出
	// /v1/sub2api/billing，按常规 interval 重排只会持续占满每周期
	// upstreamBillingProbeMaxPerCycle 个名额。
	upstreamBillingProbeUnsupportedDelayFactor = 8
	upstreamBillingProbeAccountRateScale       = 10000.0
	upstreamBillingProbeLeaderLockKey          = "upstream:billing:probe:leader"
	upstreamBillingProbeLeaderLockTTL          = 2 * time.Minute
)

// UpstreamBillingProbeMaxBatchSize limits one manual batch and one runner cycle.
const UpstreamBillingProbeMaxBatchSize = upstreamBillingProbeMaxPerCycle

// upstreamBillingRateSyncMaxMultiplier bounds the value the automatic
// write-back may push into accounts.rate_multiplier.
//
// No other code path bounds that column from above — admins may type any
// non-negative number and the only ceiling is the DECIMAL(10,4) column itself
// (999999.9999). That ceiling is meaningless as a guard: rate_multiplier
// scales the per-request account cost that feeds quota_used, so a single
// declared 999999 would exhaust any account quota on the first request and
// poison cost reporting. 100 is picked as a deliberately generous bound: it is
// two orders of magnitude above the 1.0 default and far above any plausible
// upstream resale markup, so no legitimate declaration is rejected while an
// absurd or hostile one cannot reach the quota control plane unattended.
// It only constrains the automatic path; manual edits keep their old range.
const upstreamBillingRateSyncMaxMultiplier = 100.0

var (
	ErrUpstreamBillingGroupSyncRequiresProbe = infraerrors.BadRequest("UPSTREAM_BILLING_GROUP_SYNC_REQUIRES_PROBE", "upstream group sync requires upstream billing probe")
	ErrUpstreamBillingProbeUnavailable       = infraerrors.ServiceUnavailable(
		"UPSTREAM_BILLING_PROBE_UNAVAILABLE", "upstream billing probe is unavailable",
	)
	ErrUpstreamBillingProbeAccountInvalid = infraerrors.BadRequest(
		"UPSTREAM_BILLING_PROBE_ACCOUNT_INVALID", "account is not an API key account",
	)
	ErrUpstreamBillingProbeIdentityChanged = infraerrors.Conflict(
		"UPSTREAM_BILLING_PROBE_IDENTITY_CHANGED", "account identity changed during upstream billing probe; retry the probe",
	)
	ErrUpstreamBillingRateSyncBulkConflict = infraerrors.Conflict(
		"UPSTREAM_BILLING_RATE_SYNC_BULK_CONFLICT",
		"account rate multiplier cannot be changed in bulk while upstream billing rate sync is enabled",
	)
	ErrUpstreamBillingRateSyncConflict = infraerrors.Conflict(
		"UPSTREAM_BILLING_RATE_SYNC_CONFLICT",
		"account rate multiplier cannot be changed while upstream billing rate sync is enabled",
	)
)

const (
	UpstreamBillingProbeStatusOK          = "ok"
	UpstreamBillingProbeStatusUnlimited   = "unlimited"
	UpstreamBillingProbeStatusUnsupported = "unsupported"
	UpstreamBillingProbeStatusFailed      = "failed"
	// Exhausted 表示探测本身成功、读到了明确的剩余金额、而这个金额 <= 0
	// （余额为 0 或已经欠费透支）。它既不是 ok 也不是 unsupported：上游好好地
	// 回答了「你还剩多少钱」，只是答案是「没了」或「负数」。
	UpstreamBillingProbeStatusExhausted = "exhausted"
	// Unknown 表示探测没能给出任何可以当余额用的数字，典型是只读到 new-api 的
	// 1e8 不限额哨兵、其它信号一个都读不到。它绝不触发停调：哨兵不是余额，
	// 猜错就会把还有钱的账号停掉。
	UpstreamBillingProbeStatusUnknown = "unknown"
	// Disabled 表示这个账号没有开启自动探测，压根没有余额可读。它与 unknown
	// （开了探测但还没读到）必须能分开：前者不需要排障，后者需要。
	UpstreamBillingProbeStatusDisabled = "disabled"
)

// UpstreamBillingProbeSettings controls the periodic probe runner.
//
// BalanceIntervalMinutes 只控制 /v1/usage 余额读取，IntervalMinutes 仍是
// /v1/sub2api/billing 倍率读取。旧库只存了 interval_minutes，读取时缺失的
// balance_interval_minutes 会回落到 interval_minutes，因此升级后行为不变。
type UpstreamBillingProbeSettings struct {
	Enabled                bool `json:"enabled"`
	IntervalMinutes        int  `json:"interval_minutes"`
	BalanceIntervalMinutes int  `json:"balance_interval_minutes,omitempty"`
	// StopOnZeroBalance 开启「余额探到 <= StopBelowUSD 就自动停调该账号」。
	// 用指针是因为旧库里没有这个键：缺失必须回落到默认 true，而不是 Go 的
	// 零值 false——否则升级瞬间自动停调会被静默关掉，主人以为开了其实没开。
	// 显式写 false 才是真的关掉。
	StopOnZeroBalance *bool `json:"stop_on_zero_balance,omitempty"`
	// StopBelowUSD 是停调阈值（美元）。余额 <= 它就停调，因此 0 同时覆盖
	// 「余额为 0」与「余额为负（欠费）」两种情况。默认 0。
	StopBelowUSD *float64 `json:"stop_below_usd,omitempty"`
}

// upstreamBalanceAutoSuspendReason 是本功能写进
// upstream_monitor_state.auto_suspended_reason 的唯一取值。只有带这个标记的
// 账号才会被自动恢复；其它任何原因（包括管理员手动停用）都不会被本功能碰。
const upstreamBalanceAutoSuspendReason = "balance_zero"

// defaultUpstreamBalanceStopBelowUSD 是默认停调阈值：余额 <= 0（含负数/欠费）。
const defaultUpstreamBalanceStopBelowUSD = 0.0

func upstreamBalanceStopOnZeroEnabled(settings *UpstreamBillingProbeSettings) bool {
	if settings == nil || settings.StopOnZeroBalance == nil {
		return true
	}
	return *settings.StopOnZeroBalance
}

func upstreamBalanceStopBelowUSD(settings *UpstreamBillingProbeSettings) float64 {
	if settings == nil || settings.StopBelowUSD == nil {
		return defaultUpstreamBalanceStopBelowUSD
	}
	value := *settings.StopBelowUSD
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return defaultUpstreamBalanceStopBelowUSD
	}
	return value
}

// UpstreamBillingProbeSnapshot is persisted in accounts.extra. Data is kept as
// a sanitized map so future response fields do not require a database change.
type UpstreamBillingProbeSnapshot struct {
	Status string `json:"status"`
	// UpstreamKind is the balance endpoint family the balance probe recognised
	// from the API key alone (sub2api / newapi / openai_compatible). It lives
	// next to Status rather than inside the balance so the upstream monitor
	// reads it with probe->>'upstream_kind'. Empty means not identified yet.
	UpstreamKind  string         `json:"upstream_kind,omitempty"`
	Data          map[string]any `json:"data,omitempty"`
	ReceivedAt    *time.Time     `json:"received_at,omitempty"`
	FreshUntil    *time.Time     `json:"fresh_until,omitempty"`
	LastAttemptAt time.Time      `json:"last_attempt_at"`
	NextProbeAt   time.Time      `json:"next_probe_at"`
	FailureCount  int            `json:"failure_count,omitempty"`
	HTTPStatus    int            `json:"http_status,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	// SyncedRateMultiplier records the value this probe wrote into
	// accounts.rate_multiplier. It is only set when the account opted into rate
	// sync and the declared value passed the write-back range check, so the
	// stored snapshot always answers "did this probe move the account rate, and
	// to what" without a separate history table.
	SyncedRateMultiplier *float64 `json:"synced_rate_multiplier,omitempty"`
	// RateNextProbeAt is the rate probe's own deadline. NextProbeAt stays the
	// earliest of the rate and balance deadlines so the scheduler wakes for
	// whichever half is due; the rate half uses this field to skip itself when
	// only the balance interval elapsed.
	RateNextProbeAt *time.Time `json:"rate_next_probe_at,omitempty"`
	// Balance is the /v1/usage result. It lives inside the same snapshot so any
	// path that drops the probe snapshot (key, base URL or proxy change) drops
	// the balance with it.
	Balance *UpstreamBalanceSnapshot `json:"balance,omitempty"`
}

// UpstreamBillingProbeResult is returned by manual probe endpoints.
type UpstreamBillingProbeResult struct {
	AccountID int64                         `json:"account_id"`
	Snapshot  *UpstreamBillingProbeSnapshot `json:"snapshot,omitempty"`
	Error     string                        `json:"error,omitempty"`
}

// UpstreamBillingRateSnapshotItem is the compact representation used by the
// account table's background refresh. It intentionally excludes credentials,
// runtime counters, and usage data from the response.
type UpstreamBillingRateSnapshotItem struct {
	AccountID int64                         `json:"account_id"`
	Snapshot  *UpstreamBillingProbeSnapshot `json:"snapshot"`
}

// BuildUpstreamBillingRateSnapshotItems projects account rows into the
// read-only payload used by the rate refresh endpoint. Decode snapshots here
// so malformed or legacy extra data is handled consistently with probe logic.
func BuildUpstreamBillingRateSnapshotItems(accounts []Account) []UpstreamBillingRateSnapshotItem {
	items := make([]UpstreamBillingRateSnapshotItem, 0, len(accounts))
	for _, account := range accounts {
		var snapshot *UpstreamBillingProbeSnapshot
		// The billing endpoint is supported by every API-key platform; limiting
		// this projection to OpenAI would make the background refresh erase the
		// other platforms' persisted snapshots from the table.
		if account.Type == AccountTypeAPIKey {
			snapshot = decodeUpstreamBillingProbeSnapshot(account.Extra)
		}
		items = append(items, UpstreamBillingRateSnapshotItem{
			AccountID: account.ID,
			Snapshot:  snapshot,
		})
	}
	return items
}

type upstreamBillingProbeResponse struct {
	Object                  string   `json:"object"`
	SchemaVersion           int      `json:"schema_version"`
	BillingScope            string   `json:"billing_scope"`
	GroupRateMultiplier     *float64 `json:"group_rate_multiplier"`
	UserRateMultiplier      *float64 `json:"user_rate_multiplier"`
	ResolvedRateMultiplier  *float64 `json:"resolved_rate_multiplier"`
	PeakRateEnabled         *bool    `json:"peak_rate_enabled"`
	PeakStart               *string  `json:"peak_start"`
	PeakEnd                 *string  `json:"peak_end"`
	PeakRateMultiplier      *float64 `json:"peak_rate_multiplier"`
	AppliedPeakMultiplier   *float64 `json:"applied_peak_multiplier"`
	EffectiveRateMultiplier *float64 `json:"effective_rate_multiplier"`
	Timezone                *string  `json:"timezone"`
	ObservedAt              string   `json:"observed_at"`
}

// GetUpstreamBillingProbeSettings returns defaults when the setting is absent.
func (s *SettingService) GetUpstreamBillingProbeSettings(ctx context.Context) (*UpstreamBillingProbeSettings, error) {
	defaults := defaultUpstreamBillingProbeSettings()
	if s == nil || s.settingRepo == nil {
		return defaults, nil
	}
	value, err := s.settingRepo.GetValue(ctx, SettingKeyUpstreamBillingProbeSettings)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return defaults, nil
		}
		return nil, fmt.Errorf("get upstream billing probe settings: %w", err)
	}
	if strings.TrimSpace(value) == "" {
		return defaults, nil
	}
	// 先把默认值填满再反序列化：旧库只存了 interval_minutes，缺失的
	// stop_on_zero_balance 必须回落到 true（而不是 Go 零值 false），
	// stop_below_usd 回落到 0。升级后行为因此与「显式写了默认值」一致。
	//
	// 指针字段必须各拿一份新值：直接浅拷贝会让 settings 与 defaults 共用同一个
	// bool / float64，调用方稍后改写就会连带改掉「默认值」。
	settings := *defaults
	if defaults.StopOnZeroBalance != nil {
		enabled := *defaults.StopOnZeroBalance
		settings.StopOnZeroBalance = &enabled
	}
	if defaults.StopBelowUSD != nil {
		threshold := *defaults.StopBelowUSD
		settings.StopBelowUSD = &threshold
	}
	if err := json.Unmarshal([]byte(value), &settings); err != nil {
		return nil, fmt.Errorf("parse upstream billing probe settings: %w", err)
	}
	if settings.IntervalMinutes == 0 {
		settings.IntervalMinutes = defaults.IntervalMinutes
	}
	if settings.BalanceIntervalMinutes == 0 {
		// 旧库只存了 interval_minutes：余额沿用同一个周期，升级后不多发请求。
		settings.BalanceIntervalMinutes = settings.IntervalMinutes
	}
	normalizeUpstreamBillingProbeSettings(&settings)
	return &settings, nil
}

// SetUpstreamBillingProbeSettings validates and persists the runner settings.
func (s *SettingService) SetUpstreamBillingProbeSettings(ctx context.Context, settings *UpstreamBillingProbeSettings) error {
	if s == nil || s.settingRepo == nil {
		return fmt.Errorf("setting repository is unavailable")
	}
	if settings == nil {
		return infraerrors.BadRequest("INVALID_UPSTREAM_BILLING_PROBE_SETTINGS", "settings cannot be nil")
	}
	if settings.IntervalMinutes < upstreamBillingProbeMinIntervalMinutes || settings.IntervalMinutes > upstreamBillingProbeMaxIntervalMinutes {
		return infraerrors.BadRequest(
			"INVALID_UPSTREAM_BILLING_PROBE_INTERVAL",
			fmt.Sprintf("interval_minutes must be between %d and %d", upstreamBillingProbeMinIntervalMinutes, upstreamBillingProbeMaxIntervalMinutes),
		)
	}
	if settings.BalanceIntervalMinutes == 0 {
		settings.BalanceIntervalMinutes = settings.IntervalMinutes
	} else if settings.BalanceIntervalMinutes < upstreamBillingProbeMinIntervalMinutes || settings.BalanceIntervalMinutes > upstreamBillingProbeMaxIntervalMinutes {
		return infraerrors.BadRequest(
			"INVALID_UPSTREAM_BILLING_PROBE_BALANCE_INTERVAL",
			fmt.Sprintf("balance_interval_minutes must be between %d and %d", upstreamBillingProbeMinIntervalMinutes, upstreamBillingProbeMaxIntervalMinutes),
		)
	}
	// 阈值必须是有限数：NaN / ±Inf 会让「<= 阈值」永远为假或永远为真，
	// 等于悄悄改掉停调语义，直接拒。
	if settings.StopBelowUSD != nil {
		value := *settings.StopBelowUSD
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return infraerrors.BadRequest(
				"INVALID_UPSTREAM_BILLING_PROBE_STOP_BELOW",
				"stop_below_usd must be a finite number",
			)
		}
	}
	normalizeUpstreamBillingProbeSettings(settings)
	data, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal upstream billing probe settings: %w", err)
	}
	return s.settingRepo.Set(ctx, SettingKeyUpstreamBillingProbeSettings, string(data))
}

func defaultUpstreamBillingProbeSettings() *UpstreamBillingProbeSettings {
	stopOnZero := true
	stopBelow := defaultUpstreamBalanceStopBelowUSD
	return &UpstreamBillingProbeSettings{
		Enabled:                true,
		IntervalMinutes:        upstreamBillingProbeDefaultIntervalMinutes,
		BalanceIntervalMinutes: upstreamBillingProbeDefaultIntervalMinutes,
		StopOnZeroBalance:      &stopOnZero,
		StopBelowUSD:           &stopBelow,
	}
}

func normalizeUpstreamBillingProbeSettings(settings *UpstreamBillingProbeSettings) {
	if settings.IntervalMinutes < upstreamBillingProbeMinIntervalMinutes {
		settings.IntervalMinutes = upstreamBillingProbeMinIntervalMinutes
	}
	if settings.IntervalMinutes > upstreamBillingProbeMaxIntervalMinutes {
		settings.IntervalMinutes = upstreamBillingProbeMaxIntervalMinutes
	}
	if settings.BalanceIntervalMinutes == 0 {
		settings.BalanceIntervalMinutes = settings.IntervalMinutes
	}
	if settings.BalanceIntervalMinutes < upstreamBillingProbeMinIntervalMinutes {
		settings.BalanceIntervalMinutes = upstreamBillingProbeMinIntervalMinutes
	}
	if settings.BalanceIntervalMinutes > upstreamBillingProbeMaxIntervalMinutes {
		settings.BalanceIntervalMinutes = upstreamBillingProbeMaxIntervalMinutes
	}
}

// probeIntervalsFromSettings 返回倍率与余额两个探测周期。settings 缺失时
// 都用默认周期，balance_interval_minutes 缺失时回落到 interval_minutes。
func probeIntervalsFromSettings(settings *UpstreamBillingProbeSettings) (rateMinutes, balanceMinutes int) {
	if settings == nil {
		return upstreamBillingProbeDefaultIntervalMinutes, upstreamBillingProbeDefaultIntervalMinutes
	}
	copied := *settings
	if copied.IntervalMinutes == 0 {
		copied.IntervalMinutes = upstreamBillingProbeDefaultIntervalMinutes
	}
	normalizeUpstreamBillingProbeSettings(&copied)
	return copied.IntervalMinutes, copied.BalanceIntervalMinutes
}

// UpstreamBillingProbeService discovers a remote Sub2API billing snapshot.
type UpstreamBillingProbeService struct {
	accountRepo        AccountRepository
	accountTestService *AccountTestService
	settingService     *SettingService

	parentCtx    context.Context
	parentCancel context.CancelFunc
	wg           sync.WaitGroup
	mu           sync.Mutex
	started      bool
	stopped      bool
	cycleMu      sync.Mutex
	probeGroup   singleflight.Group
	probeSlots   chan struct{}
	now          func() time.Time
	lockCache    LeaderLockCache
	db           *sql.DB
	instanceID   string
	// autoSuspendStore 是「余额为 0 自动停调」标记的读写口。生产环境留空，由
	// upstreamBalanceAutoSuspendStoreFor 依 db 构造 SQL 实现；单测里可以换成
	// 内存实现。db 为空且没有注入时，整个功能不动作（见该函数的说明）。
	autoSuspendStore upstreamBalanceAutoSuspendStore
}

type upstreamBillingProbeSnapshotWriter interface {
	UpdateUpstreamBillingProbeSnapshot(context.Context, *Account, *UpstreamBillingProbeSnapshot, *float64, BillingGroupInfo) error
}

type upstreamBillingProbeDueAccountLister interface {
	ListDueUpstreamBillingProbeAccounts(context.Context, time.Time, int) ([]Account, error)
}

func NewUpstreamBillingProbeService(
	accountRepo AccountRepository,
	accountTestService *AccountTestService,
	settingService *SettingService,
) *UpstreamBillingProbeService {
	ctx, cancel := context.WithCancel(context.Background())
	return &UpstreamBillingProbeService{
		accountRepo:        accountRepo,
		accountTestService: accountTestService,
		settingService:     settingService,
		parentCtx:          ctx,
		parentCancel:       cancel,
		probeSlots:         make(chan struct{}, upstreamBillingProbeConcurrency),
		now:                time.Now,
		instanceID:         uuid.NewString(),
	}
}

func (s *UpstreamBillingProbeService) SetLeaderLock(lockCache LeaderLockCache, db *sql.DB) {
	if s == nil {
		return
	}
	s.lockCache = lockCache
	s.db = db
}

// ProvideUpstreamBillingProbeService starts the process-wide periodic runner.
func ProvideUpstreamBillingProbeService(
	accountRepo AccountRepository,
	accountTestService *AccountTestService,
	settingService *SettingService,
	lockCache LeaderLockCache,
	db *sql.DB,
) *UpstreamBillingProbeService {
	svc := NewUpstreamBillingProbeService(accountRepo, accountTestService, settingService)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

func (s *UpstreamBillingProbeService) Start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.wg.Add(1)
	s.mu.Unlock()
	go s.runLoop()
}

func (s *UpstreamBillingProbeService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.parentCancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *UpstreamBillingProbeService) runLoop() {
	defer s.wg.Done()
	_ = s.RunDue(s.parentCtx)
	ticker := time.NewTicker(upstreamBillingProbeCycleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.parentCtx.Done():
			return
		case <-ticker.C:
			if err := s.RunDue(s.parentCtx); err != nil {
				logger.LegacyPrintf("service.upstream_billing_probe", "run_due_failed: err=%v", err)
			}
		}
	}
}

// RunDue executes at most one bounded batch of due accounts.
func (s *UpstreamBillingProbeService) RunDue(ctx context.Context) error {
	if s == nil || s.accountRepo == nil {
		return nil
	}
	s.cycleMu.Lock()
	defer s.cycleMu.Unlock()

	settings, err := s.getSettings(ctx)
	if err != nil {
		return err
	}
	if !settings.Enabled {
		return nil
	}
	runRelease, acquired, lockErr := s.tryAcquireLeaderLock(ctx, upstreamBillingProbeLeaderLockKey)
	if lockErr != nil {
		return fmt.Errorf("acquire upstream billing probe leader lock: %w", lockErr)
	}
	if !acquired {
		return nil
	}
	defer runRelease()

	lockNow := time.Now()
	cadenceRelease, acquired, lockErr := s.tryAcquireLeaderLock(ctx, upstreamBillingProbeLeaderLockKeyAt(lockNow))
	if lockErr != nil {
		return fmt.Errorf("acquire upstream billing probe cadence lock: %w", lockErr)
	}
	if !acquired {
		return nil
	}
	defer releaseUpstreamBillingProbeLeaderLock(cadenceRelease, lockNow.Truncate(upstreamBillingProbeCycleInterval).Add(upstreamBillingProbeCycleInterval))

	now := s.currentTime()
	accounts, err := s.listDueAccounts(ctx, now)
	if err != nil {
		return fmt.Errorf("list enabled upstream billing probes: %w", err)
	}
	due := make([]Account, 0, len(accounts))
	for i := range accounts {
		account := accounts[i]
		if !isUpstreamBillingProbeAccount(&account) || !account.IsActive() || !upstreamBillingProbeEnabled(&account) {
			continue
		}
		snapshot := decodeUpstreamBillingProbeSnapshot(account.Extra)
		if snapshot != nil && !snapshot.NextProbeAt.IsZero() && now.Before(snapshot.NextProbeAt) {
			continue
		}
		due = append(due, account)
	}
	sort.SliceStable(due, func(i, j int) bool {
		left := decodeUpstreamBillingProbeSnapshot(due[i].Extra)
		right := decodeUpstreamBillingProbeSnapshot(due[j].Extra)
		leftUnset := left == nil || left.NextProbeAt.IsZero()
		rightUnset := right == nil || right.NextProbeAt.IsZero()
		if leftUnset && rightUnset {
			return due[i].ID < due[j].ID
		}
		if leftUnset {
			return true
		}
		if rightUnset {
			return false
		}
		return left.NextProbeAt.Before(right.NextProbeAt)
	})
	if len(due) > upstreamBillingProbeMaxPerCycle {
		due = due[:upstreamBillingProbeMaxPerCycle]
	}

	var group errgroup.Group
	rateIntervalMinutes, balanceIntervalMinutes := probeIntervalsFromSettings(settings)
	for i := range due {
		accountID := due[i].ID
		group.Go(func() error {
			if _, probeErr := s.probeScheduledAccountWithIntervals(ctx, accountID, rateIntervalMinutes, balanceIntervalMinutes); probeErr != nil {
				logger.LegacyPrintf("service.upstream_billing_probe", "probe_due_failed: account_id=%d err=%v", accountID, probeErr)
			}
			return nil
		})
	}
	return group.Wait()
}

func (s *UpstreamBillingProbeService) listDueAccounts(ctx context.Context, now time.Time) ([]Account, error) {
	if lister, ok := s.accountRepo.(upstreamBillingProbeDueAccountLister); ok {
		return lister.ListDueUpstreamBillingProbeAccounts(ctx, now, upstreamBillingProbeMaxPerCycle)
	}
	// Non-production repositories and older adapters keep the generic path. The
	// runner still truncates before issuing network requests.
	return s.accountRepo.FindByExtraField(ctx, UpstreamBillingProbeEnabledExtraKey, true)
}

func (s *UpstreamBillingProbeService) getSettings(ctx context.Context) (*UpstreamBillingProbeSettings, error) {
	if s.settingService == nil {
		return defaultUpstreamBillingProbeSettings(), nil
	}
	return s.settingService.GetUpstreamBillingProbeSettings(ctx)
}

func (s *UpstreamBillingProbeService) GetSettings(ctx context.Context) (*UpstreamBillingProbeSettings, error) {
	return s.getSettings(ctx)
}

func (s *UpstreamBillingProbeService) UpdateSettings(ctx context.Context, settings *UpstreamBillingProbeSettings) error {
	if s == nil || s.settingService == nil {
		return ErrUpstreamBillingProbeUnavailable
	}
	return s.settingService.SetUpstreamBillingProbeSettings(ctx, settings)
}

// ProbeAccount performs one manual or scheduled probe. Manual calls ignore both switches.
func (s *UpstreamBillingProbeService) ProbeAccount(ctx context.Context, accountID int64) (*UpstreamBillingProbeSnapshot, error) {
	if s == nil || s.accountRepo == nil {
		return nil, ErrUpstreamBillingProbeUnavailable
	}
	settings, err := s.getSettings(ctx)
	if err != nil {
		return nil, err
	}
	rateIntervalMinutes, balanceIntervalMinutes := probeIntervalsFromSettings(settings)
	return s.probeAccountWithIntervals(ctx, accountID, rateIntervalMinutes, balanceIntervalMinutes)
}

func (s *UpstreamBillingProbeService) probeAccountWithIntervals(ctx context.Context, accountID int64, rateIntervalMinutes, balanceIntervalMinutes int) (*UpstreamBillingProbeSnapshot, error) {
	return s.probeAccountWithModeAndIntervals(ctx, accountID, rateIntervalMinutes, balanceIntervalMinutes, false)
}

func (s *UpstreamBillingProbeService) probeScheduledAccount(ctx context.Context, accountID int64, intervalMinutes int) (*UpstreamBillingProbeSnapshot, error) {
	return s.probeScheduledAccountWithIntervals(ctx, accountID, intervalMinutes, intervalMinutes)
}

func (s *UpstreamBillingProbeService) probeScheduledAccountWithIntervals(ctx context.Context, accountID int64, rateIntervalMinutes, balanceIntervalMinutes int) (*UpstreamBillingProbeSnapshot, error) {
	return s.probeAccountWithModeAndIntervals(ctx, accountID, rateIntervalMinutes, balanceIntervalMinutes, true)
}

func (s *UpstreamBillingProbeService) probeAccountWithModeAndIntervals(ctx context.Context, accountID int64, rateIntervalMinutes, balanceIntervalMinutes int, requireEnabled bool) (*UpstreamBillingProbeSnapshot, error) {
	key := strconv.FormatInt(accountID, 10)
	value, err, _ := s.probeGroup.Do(key, func() (any, error) {
		select {
		case s.probeSlots <- struct{}{}:
			defer func() { <-s.probeSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		account, loadErr := s.accountRepo.GetByID(ctx, accountID)
		if loadErr != nil {
			return nil, loadErr
		}
		if !isUpstreamBillingProbeAccount(account) {
			return nil, ErrUpstreamBillingProbeAccountInvalid
		}
		if requireEnabled {
			if !account.IsActive() || !upstreamBillingProbeEnabled(account) {
				return nil, nil
			}
			if snapshot := decodeUpstreamBillingProbeSnapshot(account.Extra); snapshot != nil &&
				!snapshot.NextProbeAt.IsZero() && s.currentTime().Before(snapshot.NextProbeAt) {
				return nil, nil
			}
		}
		return s.probeLoadedAccountWithIntervals(ctx, account, rateIntervalMinutes, balanceIntervalMinutes, requireEnabled)
	})
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	snapshot, ok := value.(*UpstreamBillingProbeSnapshot)
	if !ok {
		return nil, fmt.Errorf("invalid upstream billing probe result")
	}
	return snapshot, nil
}

// ProbeAccounts performs a bounded manual batch with the same concurrency limit as the runner.
func (s *UpstreamBillingProbeService) ProbeAccounts(ctx context.Context, accountIDs []int64) []UpstreamBillingProbeResult {
	if len(accountIDs) > upstreamBillingProbeMaxPerCycle {
		accountIDs = accountIDs[:upstreamBillingProbeMaxPerCycle]
	}
	results := make([]UpstreamBillingProbeResult, len(accountIDs))
	if s == nil || s.accountRepo == nil {
		for i, accountID := range accountIDs {
			results[i] = UpstreamBillingProbeResult{AccountID: accountID, Error: ErrUpstreamBillingProbeUnavailable.Error()}
		}
		return results
	}
	settings, settingsErr := s.getSettings(ctx)
	if settingsErr != nil {
		for i, accountID := range accountIDs {
			results[i] = UpstreamBillingProbeResult{AccountID: accountID, Error: safeProbeError(settingsErr)}
		}
		return results
	}
	rateIntervalMinutes, balanceIntervalMinutes := probeIntervalsFromSettings(settings)
	var group errgroup.Group
	for i, accountID := range accountIDs {
		i, accountID := i, accountID
		results[i].AccountID = accountID
		group.Go(func() error {
			snapshot, err := s.probeAccountWithIntervals(ctx, accountID, rateIntervalMinutes, balanceIntervalMinutes)
			if err != nil {
				results[i].Error = safeProbeError(err)
				return nil
			}
			results[i].Snapshot = snapshot
			return nil
		})
	}
	_ = group.Wait()
	return results
}

func upstreamBillingProbeLeaderLockKeyAt(now time.Time) string {
	return fmt.Sprintf("%s:%d", upstreamBillingProbeLeaderLockKey, now.Unix()/int64(upstreamBillingProbeCycleInterval/time.Second))
}

func (s *UpstreamBillingProbeService) tryAcquireLeaderLock(ctx context.Context, key string) (func(), bool, error) {
	lockCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.lockCache != nil {
		acquired, err := s.lockCache.TryAcquireLeaderLock(lockCtx, key, s.instanceID, upstreamBillingProbeLeaderLockTTL)
		if err != nil {
			return nil, false, err
		}
		if !acquired {
			return nil, false, nil
		}
		return func() {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer releaseCancel()
			_ = s.lockCache.ReleaseLeaderLock(releaseCtx, key, s.instanceID)
		}, true, nil
	}
	if s.db != nil {
		return tryAcquireDBAdvisoryLockWithError(lockCtx, s.db, hashAdvisoryLockID(key))
	}
	return func() {}, true, nil
}

func releaseUpstreamBillingProbeLeaderLock(release func(), releaseAt time.Time) {
	delay := time.Until(releaseAt)
	if delay <= 0 {
		release()
		return
	}
	time.AfterFunc(delay, release)
}

func (s *UpstreamBillingProbeService) SetAccountEnabled(ctx context.Context, accountID int64, enabled bool) error {
	if s == nil || s.accountRepo == nil {
		return ErrUpstreamBillingProbeUnavailable
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return err
	}
	if !isUpstreamBillingProbeAccount(account) {
		return ErrUpstreamBillingProbeAccountInvalid
	}
	updates := map[string]any{UpstreamBillingProbeEnabledExtraKey: enabled}
	if !enabled {
		updates[UpstreamBillingRateSyncEnabledExtraKey] = false
		updates[UpstreamBillingGroupSyncEnabledExtraKey] = false
	}
	return s.accountRepo.UpdateExtra(ctx, accountID, updates)
}

type upstreamBillingReply struct {
	body       []byte
	status     int
	retryAfter time.Duration
}

var errBillingUnsupported = errors.New("unsupported")

// upstreamBillingEndpointUnsupportedError 记录被上游拒绝的具体端点与状态码，
// 让 last_error 从一句无信息的 "unsupported" 变成可定位的 "404 GET /v1/sub2api/billing"。
// 它仍通过 Is 命中 errBillingUnsupported，因此 status 与退避周期保持原语义。
type upstreamBillingEndpointUnsupportedError struct {
	statusCode int
	method     string
	path       string
}

func (e *upstreamBillingEndpointUnsupportedError) Error() string {
	return fmt.Sprintf("%d %s %s", e.statusCode, e.method, e.path)
}

func (e *upstreamBillingEndpointUnsupportedError) Is(target error) bool {
	return target == errBillingUnsupported
}

const upstreamBillingUnlimitedPlanNote = "unlimited plan: hard_limit sentinel"

// withUnlimitedPlanNote 把「余额段判定为无限额度套餐」这一事实补到 last_error 上。
// 倍率段处于 unsupported 退避（8× 周期）而余额段周期更短时，每轮会复用上一份
// 快照里的 LastError 再走一次这个函数，因此重复写入必须幂等，不能一轮追一份。
func withUnlimitedPlanNote(lastError string) string {
	if lastError == "" || lastError == errBillingUnsupported.Error() {
		return upstreamBillingUnlimitedPlanNote
	}
	if strings.Contains(lastError, upstreamBillingUnlimitedPlanNote) {
		return lastError
	}
	return lastError + "; " + upstreamBillingUnlimitedPlanNote
}

func (s *UpstreamBillingProbeService) fetchBilling(ctx context.Context, account *Account, includeGroup bool, now time.Time) (upstreamBillingReply, error) {
	var result upstreamBillingReply
	if s.accountTestService == nil || s.accountTestService.httpUpstream == nil {
		return result, errors.New("transport_unavailable")
	}
	// 平台放宽后取数直读 credentials：所有 API-key 平台的密钥与自定义上游
	// 统一存放在 credentials.api_key / credentials.base_url。
	apiKey := account.GetCredential("api_key")
	if apiKey == "" {
		return result, errors.New("missing_api_key")
	}
	baseURL := account.GetCredential("base_url")
	if account.RoutesProtocolByInbound() && account.IsAdaptiveAPIProtocol() {
		baseURL = account.GetCNProtocolBaseURL(APIProtocolChatCompletions)
	}
	if account.Platform == PlatformOpenAI {
		if baseURL == "" {
			// 保持官方语义：OpenAI 账号无自定义 base 时探官方域（404 → unsupported）。
			baseURL = "https://api.openai.com"
		}
	} else if upstreamBillingProbeTargetIsOfficialAPI(baseURL) {
		// 其他平台 base_url 为空或指向官方 API 根域（前端创建时会把空值
		// 填成官方默认域，且提供 us-east-1.api.x.ai 等官方区域预设）⇒
		// 必无 /v1/sub2api/billing；不发请求，直接记 unsupported，避免
		// 拿账号 Key 周期性请求官方域的不存在路径。
		return result, errBillingUnsupported
	}
	normalizedBaseURL, err := s.accountTestService.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return result, errors.New("invalid_base_url")
	}
	proxyURL := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return result, errors.New("proxy_unavailable")
		}
		if account.Proxy.ID != *account.ProxyID {
			return result, ErrUpstreamBillingProbeIdentityChanged
		}
		proxyURL = account.Proxy.URL()
	}
	probeURL := buildOpenAIEndpointURL(normalizedBaseURL, upstreamBillingProbeEndpointPath)
	probeCtx, cancel := context.WithTimeout(ctx, upstreamBillingProbeRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return result, errors.New("request_build_failed")
	}
	if includeGroup {
		query := req.URL.Query()
		query.Set("include", "group")
		req.URL.RawQuery = query.Encode()
	}
	// OpenAI 账号保持官方 openai 传输画像；其他平台探测走默认画像。
	profile := HTTPUpstreamProfileDefault
	if account.Platform == PlatformOpenAI {
		profile = HTTPUpstreamProfileOpenAI
	}
	reqCtx := WithHTTPUpstreamProfile(req.Context(), profile)
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(reqCtx))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	var tlsProfile *tlsfingerprint.Profile
	if s.accountTestService.tlsFPProfileService != nil {
		tlsProfile = s.accountTestService.tlsFPProfileService.ResolveTLSProfile(account)
	}
	resp, err := s.accountTestService.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		return result, errors.New("request_failed")
	}
	if resp == nil || resp.Body == nil {
		return result, errors.New("empty_response")
	}
	defer func() { _ = resp.Body.Close() }()
	result.status = resp.StatusCode
	result.retryAfter = retryAfter(resp.Header, now)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, upstreamBillingProbeMaxBodyBytes+1))
	if readErr != nil {
		return result, errors.New("response_read_failed")
	}
	if len(body) > upstreamBillingProbeMaxBodyBytes {
		return result, errors.New("response_too_large")
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return result, &upstreamBillingEndpointUnsupportedError{
			statusCode: resp.StatusCode,
			method:     http.MethodGet,
			path:       upstreamBillingProbeEndpointPath,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return result, errors.New("http_error")
	}
	result.body = body
	return result, nil
}

// PreviewGroup fetches only the display text for the account editor. It does not persist probe results.
func (s *UpstreamBillingProbeService) PreviewGroup(ctx context.Context, account *Account) (*BillingGroupInfo, error) {
	// Older Antigravity relays store the same static credentials under type "upstream".
	legacyRelay := account != nil && account.Platform == PlatformAntigravity && account.Type == AccountTypeUpstream
	if !isUpstreamBillingProbeAccount(account) && !legacyRelay {
		return nil, ErrUpstreamBillingProbeAccountInvalid
	}
	reply, err := s.fetchBilling(ctx, account, true, s.currentTime())
	if errors.Is(err, errBillingUnsupported) {
		return &BillingGroupInfo{}, nil
	}
	if err != nil {
		return nil, infraerrors.New(http.StatusBadGateway, "UPSTREAM_GROUP_PREVIEW_FAILED", "Could not read group information from the upstream")
	}
	var info struct {
		Object        string `json:"object"`
		SchemaVersion int    `json:"schema_version"`
		BillingScope  string `json:"billing_scope"`
	}
	if json.Unmarshal(reply.body, &info) != nil || info.Object != "sub2api.key_billing" || info.SchemaVersion != 1 || info.BillingScope != "token" {
		return nil, infraerrors.New(http.StatusBadGateway, "UPSTREAM_GROUP_PREVIEW_INVALID", "Invalid upstream billing response")
	}
	group := upstreamBillingGroupInfo(reply.body)
	return &group, nil
}

// Treat each optional text field independently so an invalid field cannot block rate updates.
//
// The text comes from a remote upstream and is written to accounts.name / accounts.notes in the
// same UPDATE as the probe snapshot and the synced rate. Anything PostgreSQL would reject must be
// dropped here: a rejected parameter fails the whole statement, the snapshot is never stored, and
// the account is retried every scheduler tick instead of at its probe interval.
func upstreamBillingGroupInfo(body []byte) BillingGroupInfo {
	text := func(key string, multiline bool) string {
		value := gjson.GetBytes(body, key)
		// gjson returns unescaped strings as raw bytes, so invalid UTF-8 reaches us unchanged
		// even though encoding/json accepted the body. PostgreSQL rejects it (SQLSTATE 22021).
		if value.Type != gjson.String || !utf8.ValidString(value.Str) {
			return ""
		}
		// Trim first: surrounding whitespace (a trailing newline, say) is not a reason to drop the
		// field. Control characters that remain (NUL included, which PostgreSQL text cannot
		// store) have no place in display text. Notes may span lines; the name is a single line.
		trimmed := strings.TrimSpace(value.Str)
		for _, r := range trimmed {
			if unicode.IsControl(r) && (!multiline || (r != '\n' && r != '\r' && r != '\t')) {
				return ""
			}
		}
		return trimmed
	}
	name := text("group_name", false)
	// accounts.name uses Ent MaxLen(100), which counts bytes. A longer name would be accepted by
	// the VARCHAR(100) column but then fail validation on every later Ent update of the account.
	if len(name) > 100 {
		name = ""
	}
	return BillingGroupInfo{Name: name, Description: text("group_description", true)}
}

// probeLoadedAccountWithIntervals 执行一轮探测：倍率段与余额段各自判断是否
// 到期、各自记录状态。automated 为 true 时按两个周期分别跳过未到期的段；
// 手工探测（false）总是两段都跑。任何一段失败都不会清掉另一段的结果。
func (s *UpstreamBillingProbeService) probeLoadedAccountWithIntervals(
	ctx context.Context,
	account *Account,
	rateIntervalMinutes int,
	balanceIntervalMinutes int,
	automated bool,
) (*UpstreamBillingProbeSnapshot, error) {
	now := s.currentTime().UTC()
	previous := decodeUpstreamBillingProbeSnapshot(account.Extra)
	previousRate := account.BillingRateMultiplier()

	// ---- 倍率段：/v1/sub2api/billing ----
	rateDue := !automated || previous == nil || previous.RateNextProbeAt == nil || !now.Before(*previous.RateNextProbeAt)
	var (
		snapshot      *UpstreamBillingProbeSnapshot
		syncRate      *float64
		group         BillingGroupInfo
		rateReply     upstreamBillingReply
		rateNext      *time.Time
		rateProbedOK  bool
		rateAttempted bool
	)
	if !rateDue {
		// 只有余额周期到期：原样保留上一份倍率结果与它的截止时间。
		snapshot = reuseUpstreamBillingProbeSnapshot(previous)
		rateNext = previous.RateNextProbeAt
	} else if _, _, mgmtOK := upstreamNewAPIMgmtCredentials(account); mgmtOK {
		// new-api 站点（账号上填了账户管理凭据）的「上游声明倍率」是渠道所属
		// 分组的 ratio（口径 A），不走 /v1/sub2api/billing：这也省掉每轮对
		// new-api 白打一次必然 404 的模型倍率端点。
		//
		// 这条路径只读、只展示：不写回 accounts.rate_multiplier，也不触发
		// upstream_billing_rate_sync_enabled 的自动写回。
		rateAttempted = true
		data, codes, statusCode, rateErr := s.fetchNewAPIUpstreamGroupRate(ctx, account, now)
		if errors.Is(rateErr, ErrUpstreamBillingProbeIdentityChanged) {
			return nil, rateErr
		}
		if rateErr != nil {
			reason := upstreamNewAPIRateUnavailableReason
			if detail := strings.TrimSpace(codes); detail != "" {
				reason += " (" + detail + ")"
			}
			snapshot = upstreamNewAPIRateUnavailableSnapshot(previous, rateIntervalMinutes, now, statusCode, reason)
		} else {
			snapshot = newAPIUpstreamGroupRateSnapshot(data, rateIntervalMinutes, now)
			rateProbedOK = true
		}
		// 倍率段只是可选元数据：取不到时也不能让余额段停摆（余额用的是账号
		// 自己的 Key），所以显式当作「可继续跟随」。
		rateReply.status = http.StatusOK
		rateNext = probeTimePtr(snapshot.NextProbeAt)
	} else {
		rateAttempted = true
		groupSync, _ := account.Extra[UpstreamBillingGroupSyncEnabledExtraKey].(bool)
		includeGroup := groupSync && upstreamBillingProbeEnabled(account)
		reply, err := s.fetchBilling(ctx, account, includeGroup, now)
		if errors.Is(err, ErrUpstreamBillingProbeIdentityChanged) {
			return nil, err
		}
		rateReply = reply
		if err != nil {
			reason := err.Error()
			// 站点已确认是 new-api 且账号没填管理凭据时，回落端点必然 404：
			// 把缺凭据与端点一起写进 last_error，避免又只剩一句 unsupported。
			if errors.Is(err, errBillingUnsupported) && previous != nil && previous.UpstreamKind == upstreamKindNewAPI {
				reason = "missing newapi_mgmt_token/newapi_uid; " + reason
			}
			snapshot = upstreamBillingProbeFailureSnapshot(previous, rateIntervalMinutes, now, reply.status, reason, reply.retryAfter, errors.Is(err, errBillingUnsupported))
		} else if data, parseErr := parseUpstreamBillingProbeResponse(reply.body); parseErr != nil {
			snapshot = upstreamBillingProbeFailureSnapshot(previous, rateIntervalMinutes, now, reply.status, "invalid_response", reply.retryAfter, false)
		} else {
			snapshot = &UpstreamBillingProbeSnapshot{
				Status:        UpstreamBillingProbeStatusOK,
				Data:          data,
				ReceivedAt:    probeTimePtr(now),
				FreshUntil:    probeTimePtr(now.Add(2 * time.Duration(rateIntervalMinutes) * time.Minute)),
				LastAttemptAt: now,
				NextProbeAt:   now.Add(nextProbeDelay(rateIntervalMinutes, 0)),
				HTTPStatus:    reply.status,
			}
			rateProbedOK = true
			// 账号级值域与精度只在真要写回时才有影响：只观察上游声明、未开启
			// 同步的账号不因声明值不适配 accounts.rate_multiplier 而被记成探测
			// 失败并进入指数退避——探测本身成功了，原始声明照常存进快照供展示。
			if upstreamBillingRateSyncEnabled(account) {
				if value, valid := upstreamBillingProbeSyncRate(data); valid {
					syncRate = &value
					snapshot.SyncedRateMultiplier = &value
				} else {
					declared, _ := resolveAccountExtraNumber(data, "resolved_rate_multiplier")
					slog.Warn("upstream_billing_rate_sync_rejected",
						"source", "upstream_billing_probe",
						"account_id", account.ID,
						"declared_resolved_rate_multiplier", declared,
						"max_rate_multiplier", upstreamBillingRateSyncMaxMultiplier,
						"current_rate_multiplier", previousRate,
					)
				}
			}
			if includeGroup {
				group = upstreamBillingGroupInfo(reply.body)
			}
		}
		rateNext = probeTimePtr(snapshot.NextProbeAt)
	}

	// ---- 余额段：/v1/usage ----
	balanceDue := !automated || previous == nil || previous.Balance == nil || !upstreamBalanceSnapshotNotDueYet(previous.Balance, now)
	if previous == nil {
		// 从未探测过的账号（含升级后第一次）先只读倍率：倍率端点确认能响应后，
		// 下一个周期再补余额。这样升级瞬间不会把存量账号的上游请求数翻倍，
		// 也不会在没有历史结果时同时打两个端点。调度周期是分钟级，余额最多
		// 晚一轮到位。手动探测同样遵循这个顺序：第一次只出倍率，第二次才出
		// 余额，避免既有手动探测路径一次多发一个上游请求。
		balanceDue = false
	}
	// 倍率请求已因传输失败或 401/403/429 被拒；不再拿同一个 Key 打第二个端点。
	//
	// 配了管理凭据的账号走的是上面的 mgmt 倍率分支，rateReply.status 恒为 200，
	// 不会被这里拦下——倍率被拒不影响余额段。「Key 被拒但管理令牌还能用」由
	// fallbackBalanceNewAPI 内部处理：那里只试一次管理接口，不重试、不换端点，
	// 避免在退避窗口里打出重试风暴。
	if rateAttempted && !upstreamBalanceProbeFollowRate(rateReply.status) {
		balanceDue = false
	}
	var previousBalance *UpstreamBalanceSnapshot
	if previous != nil {
		previousBalance = previous.Balance
	}
	var (
		balanceNext     *time.Time
		balanceProbedOK bool
		// probedBalance 只在本轮真正读到余额时非空；停调判定只用它，绝不用
		// 上一轮遗留的 previousBalance（那是过期读数，拿它停调等于凭旧数据封号）。
		probedBalance *UpstreamBalanceSnapshot
	)
	if balanceDue {
		reply, err := s.fetchBalance(ctx, account, now)
		if errors.Is(err, ErrUpstreamBillingProbeIdentityChanged) {
			return nil, err
		}
		balance := upstreamBalanceSnapshotFromResult(reply, previousBalance, balanceIntervalMinutes, now)
		if reply.kind != "" {
			switch balance.Status {
			case UpstreamBillingProbeStatusOK, UpstreamBillingProbeStatusUnlimited,
				UpstreamBillingProbeStatusExhausted, UpstreamBillingProbeStatusUnknown:
				// 只有真正拿到上游答复时才记录站点类型：失败快照沿用上一轮的类型，
				// 免得一次网络抖动就把已识别的 new-api 站点显示成未识别。
				// exhausted / unknown 同样是上游真的回答了（一个说「没钱了」，一个
				// 只给了哨兵），站点类型照常记下，排障时才认得出这是 new-api。
				snapshot.UpstreamKind = reply.kind
			}
		}
		switch balance.Status {
		case UpstreamBillingProbeStatusOK, UpstreamBillingProbeStatusUnlimited,
			UpstreamBillingProbeStatusExhausted, UpstreamBillingProbeStatusUnknown:
			// 这四种都是「探测本身成功」：按正常周期重探。unknown 也按正常周期——
			// 哨兵读不到别的信号不代表上游坏了，缩短周期只会白打上游。
			balance.NextProbeAt = probeTimePtr(now.Add(nextProbeDelay(balanceIntervalMinutes, 0)))
			balanceProbedOK = true
		case UpstreamBillingProbeStatusUnsupported:
			balance.NextProbeAt = probeTimePtr(now.Add(unsupportedProbeDelay(balanceIntervalMinutes, reply.retryAfter)))
		default:
			balance.NextProbeAt = probeTimePtr(now.Add(upstreamBalanceFailureDelay(balance.HTTPStatus, balanceIntervalMinutes, reply.retryAfter)))
		}
		// 留痕：快照自己说清「余额读到了多少、因此被停调」或「只读到哨兵、需要人工
		// 确认」，不点开详情也能看出这个账号为什么不在调度里。
		switch balance.Status {
		case UpstreamBillingProbeStatusExhausted:
			if remaining, ok := upstreamBalanceExplicitRemaining(balance.Data); ok {
				balance.LastError = upstreamBalanceExhaustedNote(remaining)
			}
		case UpstreamBillingProbeStatusUnknown:
			// 只在还没有别的说明时补这句哨兵提示：unknown 也可能是「管理令牌缺
			// scope」这类读不到数字的失败（那时 last_error 已经带着可执行提示，
			// 数据可能是上一轮遗留的，不能拿它盖掉真正的线索）。
			if balance.LastError == "" {
				if suspected, _ := balance.Data["suspected_sentinel"].(bool); suspected {
					balance.LastError = upstreamBalanceSuspectedSentinelNote()
				}
			}
		}
		snapshot.Balance = balance
		// 余额已经明确是「无限额度套餐」时，外层不要停在 unsupported 的模糊
		// 文本上；倍率端点不支持的事实不变，把余额语义补到同一条排障串上。
		// 判定按 status（不再比较字面量），且不覆盖倍率段写下的真因
		// （例如 404 GET /v1/sub2api/billing）。
		if balance.Status == UpstreamBillingProbeStatusUnlimited &&
			snapshot.Status == UpstreamBillingProbeStatusUnsupported {
			// 倍率段在 unsupported 退避里还没到期时，余额段会按更短的周期单独唤醒并
			// 复用上一份快照里的 LastError；所以这句后缀必须幂等，不能每轮再追一份。
			snapshot.LastError = withUnlimitedPlanNote(snapshot.LastError)
		}
		balanceNext = balance.NextProbeAt
		probedBalance = balance
	} else {
		// 余额未到期或不应跟随倍率请求：保留上一次余额，不影响倍率结果。
		snapshot.Balance = previousBalance
		if previousBalance != nil {
			balanceNext = previousBalance.NextProbeAt
		}
	}
	// 本轮的快照可能是倍率段新建的（余额段被跳过），也可能是失败快照：
	// 站点类型只在真正读到余额时才会重新写，所以这里把上一轮已识别的类型
	// 带回来，免得「只跑倍率」或失败的一轮把 newapi 显示成未识别。
	if snapshot.UpstreamKind == "" && previous != nil {
		snapshot.UpstreamKind = previous.UpstreamKind
	}

	reconcileUpstreamBillingProbeSchedule(
		snapshot,
		rateNext,
		balanceNext,
		rateIntervalMinutes,
		balanceIntervalMinutes,
		rateProbedOK,
		balanceProbedOK,
		rateReply.retryAfter,
	)
	if err := s.updateSnapshot(ctx, account, snapshot, syncRate, group); err != nil {
		return nil, err
	}
	// 停调/恢复判定放在快照落库之后：只有这一轮真读到了余额才判定，而且它不参与
	// 上面的 CAS——失败只记日志，绝不影响探测结果本身。
	if probedBalance != nil {
		s.applyUpstreamBalanceAutoSuspend(ctx, account.ID, probedBalance, now)
	}
	if syncRate != nil {
		// 写回是后台任务的裸 SQL，不经过管理端路由，因此不会产生 audit_logs 行。
		// old_rate_multiplier 是本次探测开始时读到的值（写回的 CAS 不比对该列）。
		slog.Info("upstream_billing_rate_sync_applied",
			"source", "upstream_billing_probe",
			"account_id", account.ID,
			"old_rate_multiplier", previousRate,
			"new_rate_multiplier", *syncRate,
		)
	}
	return snapshot, nil
}

// reuseUpstreamBillingProbeSnapshot 复制上一份快照，用于本轮跳过倍率段时
// 保留其状态与截止时间，同时允许余额段独立更新。
func reuseUpstreamBillingProbeSnapshot(previous *UpstreamBillingProbeSnapshot) *UpstreamBillingProbeSnapshot {
	if previous == nil {
		return &UpstreamBillingProbeSnapshot{}
	}
	return &UpstreamBillingProbeSnapshot{
		Status:               previous.Status,
		UpstreamKind:         previous.UpstreamKind,
		Data:                 previous.Data,
		ReceivedAt:           previous.ReceivedAt,
		FreshUntil:           previous.FreshUntil,
		LastAttemptAt:        previous.LastAttemptAt,
		NextProbeAt:          previous.NextProbeAt,
		FailureCount:         previous.FailureCount,
		HTTPStatus:           previous.HTTPStatus,
		LastError:            previous.LastError,
		SyncedRateMultiplier: previous.SyncedRateMultiplier,
		RateNextProbeAt:      previous.RateNextProbeAt,
		Balance:              previous.Balance,
	}
}

// reconcileUpstreamBillingProbeSchedule 让 snapshot.NextProbeAt 等于倍率与
// 余额两个截止时间里更早的那个；两个周期相同且都成功时把两者对齐，避免
// 每轮出现两次唤醒。
func reconcileUpstreamBillingProbeSchedule(
	snapshot *UpstreamBillingProbeSnapshot,
	rateNext *time.Time,
	balanceNext *time.Time,
	rateIntervalMinutes int,
	balanceIntervalMinutes int,
	rateProbedOK bool,
	balanceProbedOK bool,
	rateRetryAfter time.Duration,
) {
	if snapshot == nil {
		return
	}
	if rateNext != nil {
		snapshot.RateNextProbeAt = rateNext
	}
	if snapshot.Balance != nil {
		snapshot.Balance.NextProbeAt = balanceNext
	}
	if rateProbedOK && balanceProbedOK &&
		rateIntervalMinutes == balanceIntervalMinutes &&
		rateRetryAfter == 0 &&
		rateNext != nil {
		aligned := *rateNext
		if balanceNext == nil || !balanceNext.Equal(aligned) {
			snapshot.Balance.NextProbeAt = probeTimePtr(aligned)
		}
		snapshot.NextProbeAt = aligned
		return
	}
	earliest := time.Time{}
	consider := func(candidate *time.Time) {
		if candidate == nil || candidate.IsZero() {
			return
		}
		if earliest.IsZero() || candidate.Before(earliest) {
			earliest = *candidate
		}
	}
	consider(rateNext)
	consider(balanceNext)
	if !earliest.IsZero() {
		snapshot.NextProbeAt = earliest
	}
}

// upstreamBillingProbeFailureSnapshot 构造一次失败/不支持状态的倍率快照。
// 它不落库，便于一轮探测里先完成余额段再整体写入；失败时保留上一次成功
// 的数据和时间戳，读者仍能判断它何时过期。
func upstreamBillingProbeFailureSnapshot(
	previous *UpstreamBillingProbeSnapshot,
	intervalMinutes int,
	now time.Time,
	statusCode int,
	reason string,
	retryAfterDuration time.Duration,
	unsupported bool,
) *UpstreamBillingProbeSnapshot {
	failureCount := 1
	if previous != nil {
		failureCount = previous.FailureCount + 1
	}
	status := UpstreamBillingProbeStatusFailed
	delay := nextProbeDelay(intervalMinutes, retryAfterDuration)
	if unsupported {
		status = UpstreamBillingProbeStatusUnsupported
		delay = unsupportedProbeDelay(intervalMinutes, retryAfterDuration)
	}
	nextProbeAt := now.Add(delay)
	snapshot := &UpstreamBillingProbeSnapshot{
		Status:        status,
		LastAttemptAt: now,
		NextProbeAt:   nextProbeAt,
		FailureCount:  failureCount,
		HTTPStatus:    statusCode,
		LastError:     reason,
		// 失败也占用倍率段自己的截止时间，否则下一轮双间隔调度会认为倍率
		// 段从未探测过而重复请求同一个失败端点。
		RateNextProbeAt: probeTimePtr(nextProbeAt),
	}
	if previous != nil {
		snapshot.UpstreamKind = previous.UpstreamKind
		snapshot.Data = previous.Data
		snapshot.ReceivedAt = previous.ReceivedAt
		snapshot.FreshUntil = previous.FreshUntil
		if snapshot.FreshUntil == nil && previous.Status == UpstreamBillingProbeStatusOK && previous.ReceivedAt != nil {
			snapshot.FreshUntil = probeTimePtr(previous.ReceivedAt.Add(2 * time.Duration(intervalMinutes) * time.Minute))
		}
	}
	return snapshot
}

func (s *UpstreamBillingProbeService) updateSnapshot(
	ctx context.Context,
	account *Account,
	snapshot *UpstreamBillingProbeSnapshot,
	rateMultiplier *float64,
	group BillingGroupInfo,
) error {
	writer, ok := s.accountRepo.(upstreamBillingProbeSnapshotWriter)
	if !ok {
		return ErrUpstreamBillingProbeUnavailable
	}
	return writer.UpdateUpstreamBillingProbeSnapshot(ctx, account, snapshot, rateMultiplier, group)
}

func parseUpstreamBillingProbeResponse(body []byte) (map[string]any, error) {
	var response upstreamBillingProbeResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	if response.Object != "sub2api.key_billing" || response.SchemaVersion != 1 || response.BillingScope != "token" {
		return nil, fmt.Errorf("unexpected billing response schema")
	}
	if response.GroupRateMultiplier == nil || response.ResolvedRateMultiplier == nil ||
		response.PeakRateEnabled == nil || response.EffectiveRateMultiplier == nil {
		return nil, fmt.Errorf("incomplete billing response")
	}
	for _, value := range []float64{
		*response.GroupRateMultiplier,
		*response.ResolvedRateMultiplier,
		*response.EffectiveRateMultiplier,
	} {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid billing multiplier")
		}
	}
	if response.UserRateMultiplier != nil && (*response.UserRateMultiplier < 0 || math.IsNaN(*response.UserRateMultiplier) || math.IsInf(*response.UserRateMultiplier, 0)) {
		return nil, fmt.Errorf("invalid user billing multiplier")
	}
	expectedResolved := *response.GroupRateMultiplier
	if response.UserRateMultiplier != nil {
		expectedResolved = *response.UserRateMultiplier
	}
	if !equalBillingMultiplier(*response.ResolvedRateMultiplier, expectedResolved) {
		return nil, fmt.Errorf("inconsistent resolved billing multiplier")
	}
	observedAt, err := time.Parse(time.RFC3339Nano, response.ObservedAt)
	if err != nil || observedAt.IsZero() {
		return nil, fmt.Errorf("invalid observed_at")
	}
	data := map[string]any{
		"object":                    response.Object,
		"schema_version":            response.SchemaVersion,
		"billing_scope":             response.BillingScope,
		"group_rate_multiplier":     *response.GroupRateMultiplier,
		"resolved_rate_multiplier":  *response.ResolvedRateMultiplier,
		"peak_rate_enabled":         *response.PeakRateEnabled,
		"effective_rate_multiplier": *response.EffectiveRateMultiplier,
		"observed_at":               observedAt.UTC().Format(time.RFC3339Nano),
	}
	if response.UserRateMultiplier != nil {
		data["user_rate_multiplier"] = *response.UserRateMultiplier
	}
	if *response.PeakRateEnabled {
		if response.PeakStart == nil || response.PeakEnd == nil || response.Timezone == nil ||
			response.PeakRateMultiplier == nil || response.AppliedPeakMultiplier == nil ||
			*response.PeakStart == "" || *response.PeakEnd == "" || *response.Timezone == "" ||
			*response.PeakRateMultiplier < 0 || *response.AppliedPeakMultiplier < 0 ||
			math.IsNaN(*response.PeakRateMultiplier) || math.IsInf(*response.PeakRateMultiplier, 0) ||
			math.IsNaN(*response.AppliedPeakMultiplier) || math.IsInf(*response.AppliedPeakMultiplier, 0) {
			return nil, fmt.Errorf("incomplete peak billing response")
		}
		data["peak_start"] = *response.PeakStart
		data["peak_end"] = *response.PeakEnd
		data["peak_rate_multiplier"] = *response.PeakRateMultiplier
		data["applied_peak_multiplier"] = *response.AppliedPeakMultiplier
		data["timezone"] = *response.Timezone
	}
	appliedPeak, ok := upstreamBillingPeakMultiplierAt(data, observedAt)
	if !ok {
		return nil, fmt.Errorf("invalid peak billing response")
	}
	if response.PeakRateEnabled != nil && *response.PeakRateEnabled {
		if !equalBillingMultiplier(*response.AppliedPeakMultiplier, appliedPeak) {
			return nil, fmt.Errorf("inconsistent applied peak multiplier")
		}
	} else if response.AppliedPeakMultiplier != nil && !equalBillingMultiplier(*response.AppliedPeakMultiplier, 1) {
		return nil, fmt.Errorf("inconsistent applied peak multiplier")
	}
	if !equalBillingMultiplier(*response.EffectiveRateMultiplier, *response.ResolvedRateMultiplier*appliedPeak) {
		return nil, fmt.Errorf("inconsistent effective billing multiplier")
	}
	return data, nil
}

func upstreamBillingRateAt(data map[string]any, now time.Time) (float64, bool) {
	if scope, _ := data["billing_scope"].(string); scope != "token" {
		return 0, false
	}
	base, ok := resolveAccountExtraNumber(data, "resolved_rate_multiplier")
	if !ok || base < 0 || math.IsNaN(base) || math.IsInf(base, 0) {
		return 0, false
	}
	appliedPeak, ok := upstreamBillingPeakMultiplierAt(data, now)
	if !ok {
		return 0, false
	}
	base *= appliedPeak
	if math.IsNaN(base) || math.IsInf(base, 0) {
		return 0, false
	}
	return base, true
}

// upstreamBillingProbeSyncRate converts the declared multiplier into the value
// the automatic write-back may store in accounts.rate_multiplier, at the
// precision that column supports (DECIMAL(10,4)).
//
// It reads resolved_rate_multiplier, not effective_rate_multiplier: the
// effective value folds in the peak coefficient that happened to apply at the
// instant of the probe, so writing it would freeze one probe cycle's peak (or
// off-peak) factor into a static column, while display and scheduling
// recompute the peak factor for the current time through upstreamBillingRateAt.
//
// The accepted range is deliberately narrower than the column:
//   - 0 is rejected. accountCost multiplies the request cost by this value, so
//     an upstream-declared 0 would stop quota_used from ever growing and every
//     admin-configured account quota and cost alert would silently stop
//     working. Admins may still set 0 by hand; only the automatic path refuses.
//   - anything above upstreamBillingRateSyncMaxMultiplier is rejected.
//
// A rejected declaration leaves the current multiplier untouched; the probe
// still records an OK snapshot carrying the raw declaration for display.
func upstreamBillingProbeSyncRate(data map[string]any) (float64, bool) {
	value, ok := resolveAccountExtraNumber(data, "resolved_rate_multiplier")
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	rounded := math.Round(value*upstreamBillingProbeAccountRateScale) / upstreamBillingProbeAccountRateScale
	if rounded <= 0 || rounded > upstreamBillingRateSyncMaxMultiplier {
		return 0, false
	}
	return rounded, true
}

func upstreamBillingPeakMultiplierAt(data map[string]any, now time.Time) (float64, bool) {
	peakEnabled, ok := data["peak_rate_enabled"].(bool)
	if !ok {
		return 0, false
	}
	if !peakEnabled {
		return 1, true
	}

	start, startOK := data["peak_start"].(string)
	end, endOK := data["peak_end"].(string)
	timezoneName, timezoneOK := data["timezone"].(string)
	peakMultiplier, multiplierOK := resolveAccountExtraNumber(data, "peak_rate_multiplier")
	startMinute, validStart := parseMinutes(start)
	endMinute, validEnd := parseMinutes(end)
	if !startOK || !endOK || !timezoneOK || !multiplierOK || !validStart || !validEnd ||
		startMinute >= endMinute || peakMultiplier < 0 || math.IsNaN(peakMultiplier) || math.IsInf(peakMultiplier, 0) {
		return 0, false
	}
	location, err := time.LoadLocation(timezoneName)
	if err != nil {
		return 0, false
	}

	local := now.In(location)
	minute := local.Hour()*60 + local.Minute()
	if minute >= startMinute && minute < endMinute {
		return peakMultiplier, true
	}
	return 1, true
}

func equalBillingMultiplier(left, right float64) bool {
	if math.IsNaN(left) || math.IsNaN(right) || math.IsInf(left, 0) || math.IsInf(right, 0) {
		return false
	}
	scale := math.Max(1, math.Max(math.Abs(left), math.Abs(right)))
	return math.Abs(left-right) <= 1e-9*scale
}

func decodeUpstreamBillingProbeSnapshot(extra map[string]any) *UpstreamBillingProbeSnapshot {
	if extra == nil {
		return nil
	}
	value, ok := extra[UpstreamBillingProbeExtraKey]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var snapshot UpstreamBillingProbeSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil || snapshot.Status == "" {
		return nil
	}
	// 新状态（exhausted / unknown / disabled）同样放行：它们是余额段自己写下的
	// 真实结论，若在这里被整份丢掉，调度周期会认为「从未探测过」而每轮重探，
	// 也会让停调标记之外的一切上下文凭空消失。
	switch snapshot.Status {
	case UpstreamBillingProbeStatusOK,
		UpstreamBillingProbeStatusUnsupported,
		UpstreamBillingProbeStatusFailed,
		UpstreamBillingProbeStatusExhausted,
		UpstreamBillingProbeStatusUnknown,
		UpstreamBillingProbeStatusDisabled:
	default:
		return nil
	}
	return &snapshot
}

// IsUpstreamBillingProbeIdentity reports whether an account identity may opt
// in to the upstream billing probe. `/v1/sub2api/billing` is a key-scoped
// sub2api convention shared by the supported API-key platforms (including the
// CN providers, whose official-domain accounts are short-circuited to
// "unsupported" by upstreamBillingProbeTargetIsOfficialAPI).
// Non-sub2api upstreams return 404 and the snapshot records "unsupported".
// Only AccountTypeAPIKey is in scope. OAuth/Bedrock hold no static API key to
// present at all; AccountTypeUpstream (antigravity relay accounts) does carry
// a base_url plus a static api_key, but it is deliberately left out of the
// current supported set. New antigravity relay accounts are created with
// type=apikey by the admin form, so only pre-existing type=upstream rows
// cannot turn the probe on.
func IsUpstreamBillingProbeIdentity(platform, accountType string) bool {
	return accountType == AccountTypeAPIKey && domain.IsConcretePlatform(platform)
}

func isUpstreamBillingProbeAccount(account *Account) bool {
	return account != nil && IsUpstreamBillingProbeIdentity(account.Platform, account.Type)
}

// upstreamBillingProbeOfficialAPIDomains lists the root domains of official
// provider APIs. The create form fills empty base_url values with official
// defaults (and offers official regional presets like us-east-1.api.x.ai),
// so probing them would send the account key to an official API path that
// cannot exist. Matching is by registrable root domain — exact host or any
// subdomain, after stripping the port and a trailing DNS dot — because no
// third-party sub2api relay can live under these domains, while custom
// relays (the only targets that can answer /v1/sub2api/billing) always do
// probe. OpenAI-platform accounts never reach this check: they keep the
// upstream-official behavior of probing api.openai.com.
// ollama.com is a first-class configuration here (it is the official Ollama
// Cloud API base: platform ollama_cloud accounts use https://ollama.com/v1,
// and legacy openai/anthropic-platform accounts may still point at the same
// host), and it is an official provider API just like the rest, so it belongs
// on this list.
// CN provider domains (moonshot.cn / kimi.com / bigmodel.cn / deepseek.com)
// serve the same role: official APIs that can never host /v1/sub2api/billing,
// so their accounts short-circuit to "unsupported" without a request.
var upstreamBillingProbeOfficialAPIDomains = []string{
	"anthropic.com",
	"googleapis.com",
	"x.ai",
	"grok.com",
	"openai.com",
	"ollama.com",
	"moonshot.cn",
	"kimi.com",
	"bigmodel.cn",
	"deepseek.com",
	"opencode.ai",
	"typesafe.ai",
	"commandcode.ai",
	"cline.bot",
}

func upstreamBillingProbeTargetIsOfficialAPI(baseURL string) bool {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return true
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return true
	}
	for _, domain := range upstreamBillingProbeOfficialAPIDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func upstreamBillingProbeEnabled(account *Account) bool {
	if account == nil || account.Extra == nil {
		return false
	}
	enabled, ok := account.Extra[UpstreamBillingProbeEnabledExtraKey].(bool)
	return ok && enabled
}

// upstreamBillingRateSyncEnabled is the probe-side pre-filter deciding whether
// a rate is even proposed for write-back. It is a necessary condition, not the
// authority: the repository CAS re-checks both switches against the row it
// updates, so a switch flipped between load and write can never sneak a rate in.
func upstreamBillingRateSyncEnabled(account *Account) bool {
	if account == nil || account.Extra == nil {
		return false
	}
	enabled, ok := account.Extra[UpstreamBillingRateSyncEnabledExtraKey].(bool)
	return ok && enabled && upstreamBillingProbeEnabled(account)
}

func (s *UpstreamBillingProbeService) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func nextProbeDelay(intervalMinutes int, retryAfterDuration time.Duration) time.Duration {
	if retryAfterDuration < 0 {
		retryAfterDuration = 0
	}
	if retryAfterDuration > upstreamBillingProbeMaxDelay {
		retryAfterDuration = upstreamBillingProbeMaxDelay
	}
	interval := time.Duration(intervalMinutes) * time.Minute
	if interval < upstreamBillingProbeMinIntervalMinutes*time.Minute {
		interval = upstreamBillingProbeMinIntervalMinutes * time.Minute
	}
	if interval > upstreamBillingProbeMaxDelay {
		interval = upstreamBillingProbeMaxDelay
	}
	jitterRange := interval / 5
	if jitterRange > 5*time.Minute {
		jitterRange = 5 * time.Minute
	}
	if jitterRange > 0 {
		interval += time.Duration(rand.Int64N(int64(jitterRange)*2+1)) - jitterRange
	}
	if retryAfterDuration > interval {
		// Retry-After is an explicit upstream instruction; honor it over the
		// local backoff interval, clamped to the same 24h ceiling.
		return retryAfterDuration
	}
	if interval > upstreamBillingProbeMaxDelay {
		return upstreamBillingProbeMaxDelay
	}
	return interval
}

// unsupportedProbeDelay 拉长 unsupported 账号的重探间隔，让无效候选自然退出
// 热队列，不再和真正接入 sub2api 的中转账号抢每周期的探测名额。
// 仍按 upstreamBillingProbeMaxDelay 封顶，保证上游后来接入 sub2api 时最迟一天
// 内会被重新发现；base 本身亦受 24h 封顶保护。
func unsupportedProbeDelay(intervalMinutes int, retryAfterDuration time.Duration) time.Duration {
	base := nextProbeDelay(intervalMinutes, retryAfterDuration)
	if base >= upstreamBillingProbeMaxDelay {
		return base
	}
	stretched := base * upstreamBillingProbeUnsupportedDelayFactor
	if stretched > upstreamBillingProbeMaxDelay {
		return upstreamBillingProbeMaxDelay
	}
	return stretched
}

func retryAfter(header http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := at.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}

func probeTimePtr(value time.Time) *time.Time {
	return &value
}

func safeProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrUpstreamBillingProbeAccountInvalid) {
		return ErrUpstreamBillingProbeAccountInvalid.Error()
	}
	if errors.Is(err, ErrUpstreamBillingProbeUnavailable) {
		return ErrUpstreamBillingProbeUnavailable.Error()
	}
	return "probe_failed"
}
