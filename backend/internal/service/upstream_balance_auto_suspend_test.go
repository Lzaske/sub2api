package service

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// upstreamBalanceAutoSuspendMemoryStore 是标记的内存实现，语义与 SQL 版一致：
// Clear 只清 reason 匹配的标记，Mark 幂等。
type upstreamBalanceAutoSuspendMemoryStore struct {
	mu       sync.Mutex
	markers  map[int64]upstreamBalanceAutoSuspendMemoryMarker
	reads    int
	marks    int
	clears   int
	markErr  error
	clearErr error
}

type upstreamBalanceAutoSuspendMemoryMarker struct {
	reason  string
	at      time.Time
	balance float64
}

func newUpstreamBalanceAutoSuspendMemoryStore() *upstreamBalanceAutoSuspendMemoryStore {
	return &upstreamBalanceAutoSuspendMemoryStore{markers: map[int64]upstreamBalanceAutoSuspendMemoryMarker{}}
}

func (s *upstreamBalanceAutoSuspendMemoryStore) UpstreamBalanceAutoSuspendMarker(
	_ context.Context, accountID int64,
) (string, *time.Time, *float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	marker, ok := s.markers[accountID]
	if !ok {
		return "", nil, nil, nil
	}
	at := marker.at
	balance := marker.balance
	return marker.reason, &at, &balance, nil
}

func (s *upstreamBalanceAutoSuspendMemoryStore) MarkUpstreamBalanceAutoSuspended(
	_ context.Context, accountID int64, reason string, at time.Time, balance float64,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks++
	if s.markErr != nil {
		return s.markErr
	}
	s.markers[accountID] = upstreamBalanceAutoSuspendMemoryMarker{reason: reason, at: at, balance: balance}
	return nil
}

func (s *upstreamBalanceAutoSuspendMemoryStore) ClearUpstreamBalanceAutoSuspended(
	_ context.Context, accountID int64, reason string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clears++
	if s.clearErr != nil {
		return s.clearErr
	}
	if marker, ok := s.markers[accountID]; ok && marker.reason == reason {
		delete(s.markers, accountID)
	}
	return nil
}

func (s *upstreamBalanceAutoSuspendMemoryStore) marker(accountID int64) (upstreamBalanceAutoSuspendMemoryMarker, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	marker, ok := s.markers[accountID]
	return marker, ok
}

func upstreamBalanceAutoSuspendTestAccount(schedulable bool) *Account {
	return &Account{
		ID:          901,
		Name:        "auto-suspend",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: schedulable,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-auto-suspend-fixture",
			"base_url": "https://relay.example.com/v1",
		},
	}
}

func upstreamBalanceAutoSuspendTestSnapshot(status string, data map[string]any) *UpstreamBalanceSnapshot {
	return &UpstreamBalanceSnapshot{Status: status, Data: data, HTTPStatus: 200}
}

func upstreamBalanceAutoSuspendTestService(t *testing.T, account *Account) (
	*UpstreamBillingProbeService, *upstreamBillingProbeAccountRepo, *upstreamBalanceAutoSuspendMemoryStore,
) {
	t.Helper()
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc := newUpstreamBillingProbeTestService(repo, &upstreamBillingProbeHTTPStub{}, &upstreamBillingProbeSettingRepo{})
	store := newUpstreamBalanceAutoSuspendMemoryStore()
	svc.autoSuspendStore = store
	return svc, repo, store
}

func upstreamBalanceAutoSuspendSettings(enabled bool, threshold *float64) *UpstreamBillingProbeSettings {
	stop := enabled
	settings := &UpstreamBillingProbeSettings{
		Enabled:           true,
		IntervalMinutes:   30,
		StopOnZeroBalance: &stop,
	}
	if threshold != nil {
		value := *threshold
		settings.StopBelowUSD = &value
	}
	return settings
}

// ---- 纯判定 ----

func TestUpstreamBalanceAutoSuspendDecideStopsOnZeroAndNegative(t *testing.T) {
	settings := upstreamBalanceAutoSuspendSettings(true, nil)
	account := upstreamBalanceAutoSuspendTestAccount(true)
	for _, remaining := range []float64{0, -0.01, -3.2} {
		decision, value := upstreamBalanceAutoSuspendDecide(
			settings,
			upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": remaining}),
			account,
			"",
		)
		require.Equal(t, upstreamBalanceAutoSuspendStop, decision, "remaining=%v", remaining)
		require.Equal(t, remaining, value)
	}
	// ok 状态也可能带 <= 0 的钱包：阈值判定只看金额，不看状态名。
	decision, _ := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"wallet_balance": -1.0}),
		account,
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendStop, decision)
}

func TestUpstreamBalanceAutoSuspendDecideKeepsPositiveBalance(t *testing.T) {
	settings := upstreamBalanceAutoSuspendSettings(true, nil)
	account := upstreamBalanceAutoSuspendTestAccount(true)
	decision, value := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 0.01}),
		account,
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
	require.Equal(t, 0.01, value)
}

func TestUpstreamBalanceAutoSuspendDecideNeverStopsUnlimited(t *testing.T) {
	settings := upstreamBalanceAutoSuspendSettings(true, nil)
	account := upstreamBalanceAutoSuspendTestAccount(true)
	// 即使带一个 <= 0 的钱包数字：上游明确说这把 Key 不限额，账户是否还有钱是
	// 另一件事，猜错会把能用的账号停掉。
	decision, _ := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusUnlimited, map[string]any{
			"unlimited": true, "wallet_balance": -5.0,
		}),
		account,
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
}

func TestUpstreamBalanceAutoSuspendDecideIgnoresUntrustworthySnapshots(t *testing.T) {
	settings := upstreamBalanceAutoSuspendSettings(true, nil)
	account := upstreamBalanceAutoSuspendTestAccount(true)
	cases := map[string]*UpstreamBalanceSnapshot{
		"failed":      upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusFailed, map[string]any{"remaining": -1.0}),
		"unsupported": upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusUnsupported, map[string]any{"remaining": -1.0}),
		"unknown":     upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusUnknown, map[string]any{"remaining": -1.0}),
		"disabled":    upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusDisabled, map[string]any{"remaining": -1.0}),
		// 状态成功但没有任何明确金额（哨兵 / 只有已用金额）：读不到就不动。
		"no amount": upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusUnknown, map[string]any{"suspected_sentinel": true}),
		"only used": upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"used": 3.0}),
		// 非有限数绝不能参与比较。
		"nan":     upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": math.NaN()}),
		"infinite": upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": math.Inf(-1)}),
		"nil data": upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, nil),
	}
	for name, snapshot := range cases {
		t.Run(name, func(t *testing.T) {
			decision, _ := upstreamBalanceAutoSuspendDecide(settings, snapshot, account, "")
			require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
		})
	}
	// 余额快照整体缺失同样不动。
	decision, _ := upstreamBalanceAutoSuspendDecide(settings, nil, account, "")
	require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
}

func TestUpstreamBalanceAutoSuspendDecideRespectsThreshold(t *testing.T) {
	threshold := 5.0
	settings := upstreamBalanceAutoSuspendSettings(true, &threshold)
	account := upstreamBalanceAutoSuspendTestAccount(true)
	stop, _ := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 5.0}),
		account,
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendStop, stop, "remaining == threshold must stop")
	keep, _ := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 5.01}),
		account,
		"",
	)
	require.Equal(t, upstreamBalanceAutoSuspendNoop, keep)
}

func TestUpstreamBalanceAutoSuspendDecideDisabledSwitchIsNoop(t *testing.T) {
	settings := upstreamBalanceAutoSuspendSettings(false, nil)
	account := upstreamBalanceAutoSuspendTestAccount(false)
	// 关掉开关后即使带着标记、余额也回正了，也一律不动。
	decision, _ := upstreamBalanceAutoSuspendDecide(
		settings,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 12.0}),
		account,
		upstreamBalanceAutoSuspendReason,
	)
	require.Equal(t, upstreamBalanceAutoSuspendNoop, decision)
}

// ---- 带副作用的应用 ----

func TestApplyUpstreamBalanceAutoSuspendStopsAndMarks(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(true)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	now := time.Date(2026, 12, 11, 3, 0, 0, 0, time.UTC)

	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": -3.2}),
		now,
	)

	require.Equal(t, []upstreamBillingProbeSchedulableCall{{ID: account.ID, Schedulable: false}}, repo.schedulableCalls)
	marker, ok := store.marker(account.ID)
	require.True(t, ok, "the suspend marker must be written so the account can be resumed later")
	require.Equal(t, upstreamBalanceAutoSuspendReason, marker.reason)
	require.Equal(t, now, marker.at.UTC())
	require.Equal(t, -3.2, marker.balance, "the balance read at suspension time must be kept as evidence")
}

func TestApplyUpstreamBalanceAutoSuspendResumesAndClearsMarker(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(false)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	now := time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC)
	require.NoError(t, store.MarkUpstreamBalanceAutoSuspended(
		context.Background(), account.ID, upstreamBalanceAutoSuspendReason, now.Add(-time.Hour), -3.2))

	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 8.0}),
		now,
	)

	require.Equal(t, []upstreamBillingProbeSchedulableCall{{ID: account.ID, Schedulable: true}}, repo.schedulableCalls)
	_, ok := store.marker(account.ID)
	require.False(t, ok, "the marker must be cleared once the account is resumed")
}

func TestApplyUpstreamBalanceAutoSuspendNeverTouchesManuallyDisabledAccount(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(false)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)

	// 余额确实 <= 0，但账号是别人（管理员手工 / 过期 / 冷却）停的：绝不写标记，
	// 否则余额回正时会把别人的决定覆盖掉。
	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": 0.0}),
		time.Now().UTC(),
	)

	require.Empty(t, repo.schedulableCalls)
	require.Equal(t, 0, store.marks, "a foreign suspension must never be marked as ours")
	_, ok := store.marker(account.ID)
	require.False(t, ok)
}

func TestApplyUpstreamBalanceAutoSuspendDoesNotRestoreForeignSuspension(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(false)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)

	// 余额回正但没有本功能的标记：这是别人停的账号，绝不恢复。
	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 8.0}),
		time.Now().UTC(),
	)

	require.Empty(t, repo.schedulableCalls)
	require.Equal(t, 0, store.clears)
}

func TestApplyUpstreamBalanceAutoSuspendDropsMarkerWhenAdminReEnabled(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(true)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	now := time.Now().UTC()
	require.NoError(t, store.MarkUpstreamBalanceAutoSuspended(
		context.Background(), account.ID, upstreamBalanceAutoSuspendReason, now.Add(-time.Hour), -3.2))

	// 标记还在、余额已回正、但账号已经是可调度的：管理员手工重新启用过。
	// 只清标记，绝不再把它停回去。
	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 8.0}),
		now,
	)

	require.Empty(t, repo.schedulableCalls, "an admin decision must not be overwritten")
	_, ok := store.marker(account.ID)
	require.False(t, ok, "the stale marker must be cleared")
}

func TestApplyUpstreamBalanceAutoSuspendDoesNotResumeInactiveAccount(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(false)
	account.Status = StatusDisabled
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	now := time.Now().UTC()
	require.NoError(t, store.MarkUpstreamBalanceAutoSuspended(
		context.Background(), account.ID, upstreamBalanceAutoSuspendReason, now.Add(-time.Hour), -3.2))

	// 账号已被管理员停用：恢复它会覆盖这个决定。
	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusOK, map[string]any{"remaining": 8.0}),
		now,
	)

	require.Empty(t, repo.schedulableCalls)
	_, ok := store.marker(account.ID)
	require.True(t, ok, "the marker stays so the account can still be resumed if it becomes active again")
}

func TestApplyUpstreamBalanceAutoSuspendRollsBackMarkerWhenStopFails(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(true)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	repo.setSchedulableErr = errors.New("scheduler outbox unavailable")

	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": 0.0}),
		time.Now().UTC(),
	)

	// 停调失败：标记必须立刻撤掉，否则账号还在调度里却带着「已停调」标记，
	// 余额回正时会被「恢复」一次本来就没停的账号。
	_, ok := store.marker(account.ID)
	require.False(t, ok)
	require.Equal(t, 1, store.marks)
	require.Equal(t, 1, store.clears)
}

func TestApplyUpstreamBalanceAutoSuspendSkipsWhenMarkerWriteFails(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(true)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	store.markErr = errors.New("upstream_monitor_state unavailable")

	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": 0.0}),
		time.Now().UTC(),
	)

	// 标记写不进去就不能停：停了却记不下标记，就永远没法安全恢复。
	require.Empty(t, repo.schedulableCalls)
	require.Equal(t, 1, store.marks)
	require.Equal(t, 0, store.clears)
}

func TestApplyUpstreamBalanceAutoSuspendDisabledSwitchTouchesNothing(t *testing.T) {
	account := upstreamBalanceAutoSuspendTestAccount(true)
	svc, repo, store := upstreamBalanceAutoSuspendTestService(t, account)
	stop := false
	settings := &UpstreamBillingProbeSettings{Enabled: true, IntervalMinutes: 30, StopOnZeroBalance: &stop}
	require.NoError(t, svc.settingService.SetUpstreamBillingProbeSettings(context.Background(), settings))

	svc.applyUpstreamBalanceAutoSuspend(
		context.Background(),
		account.ID,
		upstreamBalanceAutoSuspendTestSnapshot(UpstreamBillingProbeStatusExhausted, map[string]any{"remaining": -3.2}),
		time.Now().UTC(),
	)

	// 关掉开关：一条标记 SQL 都不发，行为与升级前逐字一致。
	require.Empty(t, repo.schedulableCalls)
	require.Equal(t, 0, store.reads)
	require.Equal(t, 0, store.marks)
	require.Equal(t, 0, store.clears)
}

// ---- 留痕文本 ----

func TestUpstreamBalanceExhaustedNoteCarriesTheAmount(t *testing.T) {
	note := upstreamBalanceExhaustedNote(-3.2)
	require.Contains(t, note, "-3.2")
	require.Contains(t, note, "auto-suspended")
	// 0 与正数都带符号，避免「欠费」与「刚好用完」看起来一样。
	require.Contains(t, upstreamBalanceExhaustedNote(0), "+0.00000000")
}

func TestUpstreamBalanceSuspectedSentinelNoteDemandsManualCheck(t *testing.T) {
	note := upstreamBalanceSuspectedSentinelNote()
	require.Contains(t, note, "sentinel")
	require.Contains(t, note, "manual confirmation required")
}
