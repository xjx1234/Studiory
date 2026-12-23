package adminservice

import (
	"context"

	"backend/internal/repo"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"
	"backend/pkg/pagination"
)

// CursorPage 保留后台列表的响应类型和原有 v1 游标格式。
type CursorPage = pagination.CursorPage[UserItem]

func filterKey(in ListInput) baseservice.CursorScope {
	return baseservice.NewCursorScope(in.Status + "\x00" + in.Keyword)
}

func encodeCursor(u *repo.User, in ListInput) string {
	return filterKey(in).Encode(repo.ListPosition{CreatedAt: u.CreatedAt, ID: u.ID})
}

func (s *adminServiceImpl) ListUsersByCursor(ctx context.Context, in ListInput, cursor string, size int) (CursorPage, error) {
	if size < 1 || size > pagination.MaxPageSize || (in.Status != "" && !isValidStatus(in.Status)) {
		return CursorPage{}, domainerr.New(domainerr.CodeInvalidArgument, "invalid cursor page parameters")
	}
	after, err := filterKey(in).Decode(cursor)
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
