package handler

import (
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// userInflightOnly 读取 inflight_only 查询参数。
func userInflightOnly(c *gin.Context) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(c.Query("inflight_only")))
	return err == nil && value
}

// writeUserInflightOnly 只返回当前用户还在跑（未落库）的请求。
func writeUserInflightOnly(c *gin.Context, filters usagestats.UsageLogFilters) {
	page, pageSize := response.ParsePagination(c)
	now := time.Now()
	live := service.VisibleUsageInflight(c.Request.Context(), filters.UserID, filters, nil)
	pageRows, total := service.PageUsageInflight(live, page, pageSize)

	out := make([]dto.UsageLog, 0, len(pageRows))
	for i := range pageRows {
		out = append(out, dto.UsageLogFromInflight(pageRows[i], now))
	}
	response.Paginated(c, out, int64(total), page, pageSize)
}
