package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// setOpsSelectedAccount 除了写 ops_account_id，还必须把本次选中的账号发布到
// gin 的加锁 key 表。在途请求中间件的后台快照 goroutine 读不到 handler 之后
// 替换的 c.Request context，只能通过这个已发布的 context 拿到 AccountID。
func TestSetOpsSelectedAccountPublishesInflightRequestContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, EndpointMessages, nil)

	setOpsSelectedAccount(c, 42, service.PlatformAnthropic)

	published, exists := c.Get(service.UsageInflightRequestContextKey)
	require.True(t, exists, "选号后必须发布在途请求 context")
	ctx, ok := published.(context.Context)
	require.True(t, ok, "发布的值必须是 context.Context")

	accountID, ok := ctx.Value(ctxkey.AccountID).(int64)
	require.True(t, ok, "发布 context 里必须带 ctxkey.AccountID")
	require.Equal(t, int64(42), accountID)

	platform, _ := ctx.Value(ctxkey.Platform).(string)
	require.Equal(t, service.PlatformAnthropic, platform)
}
