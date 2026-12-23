package adminservice

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"time"

	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/pkg/pagination"

	"github.com/google/uuid"
)

// CursorPage 不查询总数。next_cursor 为空表示没有下一页。
type CursorPage struct {
	Items      []UserItem `json:"items"`
	NextCursor string     `json:"next_cursor"`
}

// 只绑定筛选条件，允许翻页时调节批量大小。摘要用于检测误用，不作为授权凭据。
func filterKey(in ListInput) string {
	sum := sha256.Sum256([]byte(in.Status + "\x00" + in.Keyword))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// 不使用 UserItem 的秒级展示时间，否则同秒内不同时刻的记录会漏掉。
const cursorTime = "2006-01-02T15:04:05.000000Z"

func encodeCursor(u *repo.User, in ListInput) string {
	raw := "v1|" + u.CreatedAt.UTC().Format(cursorTime) + "|" + u.ID.String() + "|" + filterKey(in)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(token string, in ListInput) (*repo.UserListPosition, error) {
	if token == "" {
		return nil, nil
	}
	invalid := domainerr.New(domainerr.CodeInvalidArgument, "invalid user cursor")
	if len(token) > 160 || strings.ContainsAny(token, "\r\n") {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, invalid
	}
	fields := strings.Split(string(raw), "|")
	if len(fields) != 4 || fields[0] != "v1" || fields[3] != filterKey(in) {
		return nil, invalid
	}
	at, err := time.Parse(cursorTime, fields[1])
	if err != nil || at.Year() < 1000 || at.Format(cursorTime) != fields[1] {
		return nil, invalid
	}
	id, err := uuid.Parse(fields[2])
	if err != nil || id.String() != fields[2] {
		return nil, invalid
	}
	return &repo.UserListPosition{CreatedAt: at, ID: id}, nil
}

func (s *adminServiceImpl) ListUsersByCursor(ctx context.Context, in ListInput, cursor string, size int) (CursorPage, error) {
	if size < 1 || size > pagination.MaxPageSize || (in.Status != "" && !isValidStatus(in.Status)) {
		return CursorPage{}, domainerr.New(domainerr.CodeInvalidArgument, "invalid cursor page parameters")
	}
	after, err := decodeCursor(cursor, in)
	if err != nil {
		return CursorPage{}, err
	}
	rows, err := s.users.List(ctx, &repo.ListUsersParams{Keyword: in.Keyword, Status: in.Status, After: after, Limit: int32(size + 1)})
	if err != nil {
		s.LogInternal(ctx, "ListUsersByCursor list", err)
		return CursorPage{}, domainerr.Wrap(domainerr.CodeInternal, "list users by cursor", err)
	}
	result := CursorPage{Items: make([]UserItem, 0, min(size, len(rows)))}
	if len(rows) > size {
		rows = rows[:size]
		result.NextCursor = encodeCursor(rows[size-1], in)
	}
	for _, u := range rows {
		result.Items = append(result.Items, toUserItem(u))
	}
	return result, nil
}
