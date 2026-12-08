package admin

import (
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// adminInflightOnly 读取 inflight_only 查询参数。
func adminInflightOnly(c *gin.Context) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(c.Query("inflight_only")))
	return err == nil && value
}

// writeAdminInflightOnly 只返回还在跑（未落库）的请求。
// 在途记录来自 Redis，不参与 usage_logs 的分页，因此这里单独分页。
func writeAdminInflightOnly(c *gin.Context, filters usagestats.UsageLogFilters) {
	page, pageSize := response.ParsePagination(c)

	// 受限管理密钥不返回在途明细，避免越权看到其他用户/账号。
	if adminaccess.RestrictedFromContext(c.Request.Context()) != nil {
		response.Paginated(c, make([]dto.AdminUsageLog, 0), 0, page, pageSize)
		return
	}

	liveFilters := filters
	liveID := strings.TrimSpace(filters.RequestID)
	if strings.HasPrefix(liveID, "=") || strings.HasPrefix(liveID, "^") {
		liveID = strings.TrimSpace(liveID[1:])
	}
	liveFilters.RequestID = service.NormalizeUsageRequestIDKey(liveID)

	now := time.Now()
	live := service.VisibleUsageInflight(c.Request.Context(), filters.UserID, liveFilters, nil)
	pageRows, total := service.PageUsageInflight(live, page, pageSize)

	out := make([]dto.AdminUsageLog, 0, len(pageRows))
	for i := range pageRows {
		out = append(out, dto.AdminUsageLogFromInflight(pageRows[i], now))
	}
	response.Paginated(c, out, int64(total), page, pageSize)
}
