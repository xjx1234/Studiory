package pagination

import (
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"
)

// CursorPage 不查总数。next_cursor 为空表示没有下一页。
type CursorPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

// ParseCursorQuery 用于用户业务模块的 cursor + limit 通道。拒绝有歧义的参数，
// 包括 URL 解码失败的游标（不能静默退回第一页）。后台用户列表沿用 page_size。
func ParseCursorQuery(c *gin.Context) (token string, limit int, ok bool) {
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || q.Has("page") || q.Has("page_size") || len(q["cursor"]) > 1 || len(q["limit"]) > 1 {
		return "", 0, false
	}
	limit = DefaultPageSize
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > MaxPageSize {
			return "", 0, false
		}
	}
	return q.Get("cursor"), limit, true
}
