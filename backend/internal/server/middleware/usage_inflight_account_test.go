package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 后台快照必须优先采用 handler 发布的 context：中间件入口时抓到的 requestCtx
// 早于选号，AccountID 恒为 0，管理端在途列表会一直显示「等待分配账户」。
func TestUsageInflightSnapshotPicksPublishedAccountContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	state := &usageInflightWriteState{
		ginCtx:     c,
		requestCtx: context.Background(), // 入口快照：没有账号
		snap: service.UsageInflightSnapshot{
			RequestID: "req-inflight-account",
			UserID:    7,
			StartedAt: time.Now(),
		},
	}

	updated := context.WithValue(c.Request.Context(), ctxkey.AccountID, int64(4242))
	c.Set(service.UsageInflightRequestContextKey, updated)

	snap := state.snapshotLocked()
	require.Equal(t, int64(4242), snap.AccountID)
}

// 没有发布 context 时（例如未选号阶段）保持原行为，AccountID 为 0。
func TestUsageInflightSnapshotKeepsZeroAccountWithoutPublication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	state := &usageInflightWriteState{
		ginCtx:     c,
		requestCtx: context.Background(),
		snap: service.UsageInflightSnapshot{
			RequestID: "req-inflight-no-account",
			UserID:    7,
			StartedAt: time.Now(),
		},
	}

	snap := state.snapshotLocked()
	require.Zero(t, snap.AccountID)
}
