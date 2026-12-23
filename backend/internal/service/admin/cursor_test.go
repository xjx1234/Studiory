package adminservice

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/internal/testutil"
)

// 游标通道不得调用 COUNT，也不以页码推算 OFFSET。
type cursorOnlyRepo struct{ *testutil.FakeUserRepo }

func (r cursorOnlyRepo) Count(context.Context, string, string) (int64, error) {
	panic("unexpected count")
}

func (r cursorOnlyRepo) List(ctx context.Context, p *repo.ListUsersParams) ([]*repo.User, error) {
	if p.Offset != 0 {
		panic("unexpected offset")
	}
	return r.FakeUserRepo.List(ctx, p)
}

func TestCursorTraversal(t *testing.T) {
	users := testutil.NewFakeUserRepo()
	svc := New(cursorOnlyRepo{users})
	in := ListInput{Keyword: "match", Status: repo.StatusActive}
	at := time.Date(2026, 12, 1, 10, 0, 0, 654321000, time.FixedZone("UTC+8", 8*60*60))
	first := seedUser(users, repo.RoleUser, repo.StatusActive, "match1", at)
	second := seedUser(users, repo.RoleUser, repo.StatusActive, "match2", at.Add(-time.Microsecond))
	third := seedUser(users, repo.RoleUser, repo.StatusActive, "match3", at.Add(-2*time.Microsecond))
	seedUser(users, repo.RoleUser, repo.StatusDisabled, "match4", at)
	seedUser(users, repo.RoleUser, repo.StatusActive, "other", at)
	page, err := svc.ListUsersByCursor(t.Context(), in, "", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != first.ID.String() || page.NextCursor == "" {
		t.Fatalf("first page: %+v err=%v", page, err)
	}
	// 删除游标行、插入更新的记录，不得令续页重复或跳过旧记录。
	delete(users.Users, first.ID)
	seedUser(users, repo.RoleUser, repo.StatusActive, "match5", at.Add(time.Second))
	last, err := svc.ListUsersByCursor(t.Context(), in, page.NextCursor, 2)
	if err != nil || len(last.Items) != 2 || last.Items[0].ID != second.ID.String() || last.Items[1].ID != third.ID.String() || last.NextCursor != "" {
		t.Fatalf("last page: %+v err=%v", last, err)
	}
	empty, err := svc.ListUsersByCursor(t.Context(), in, encodeCursor(third, in), 10)
	if err != nil || empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Fatalf("empty page: %+v err=%v", empty, err)
	}
}

// 固定抽取共用编解码器之前的线上协议，避免滚动发布时旧游标失效。
func TestAdminCursorV1Compatibility(t *testing.T) {
	const token = "djF8MjAyNi0xMi0wMVQwMjowMDowMC4xMjM0NTZafDAwMDAwMDAwLTAwMDAtMDAwMC0wMDAwLTAwMDAwMDAwMDAwMHxpdkE0NzRpX3JxUDE0Q2VCQjhBdDhyaldSdk9JRldQR2RCSWRaSnZUMmdB"
	in := ListInput{Status: repo.StatusActive, Keyword: "example"}
	u := &repo.User{CreatedAt: time.Date(2026, 12, 1, 2, 0, 0, 123456000, time.UTC)}
	if encodeCursor(u, in) != token {
		t.Fatal("admin cursor format changed")
	}
	got, err := filterKey(in).Decode(token)
	if err != nil || got == nil || got.ID != u.ID || !got.CreatedAt.Equal(u.CreatedAt) {
		t.Fatalf("legacy admin cursor: %+v, %v", got, err)
	}
}

func TestCursorInvalidInput(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())
	in := ListInput{Keyword: "example", Status: repo.StatusActive}
	u := &repo.User{CreatedAt: time.Now().UTC()}
	good := encodeCursor(u, in)
	for _, other := range []ListInput{{Keyword: "other", Status: repo.StatusActive}, {Keyword: "example", Status: repo.StatusDisabled}, {Status: "bad"}} {
		if _, err := svc.ListUsersByCursor(t.Context(), other, good, 10); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
			t.Errorf("filter change: %v", err)
		}
	}
	for _, bad := range []string{
		"bad!", good + "\n", strings.Repeat("a", 161),
		base64.RawURLEncoding.EncodeToString([]byte("v1|bad|bad|" + string(filterKey(in)))),
		base64.RawURLEncoding.EncodeToString([]byte("v1|2026-01-01T00:00:00.000000Z|bad|" + string(filterKey(in)))),
	} {
		if _, err := svc.ListUsersByCursor(t.Context(), in, bad, 10); !domainerr.IsCode(err, domainerr.CodeInvalidArgument) {
			t.Errorf("malformed cursor: %v", err)
		}
	}
}
