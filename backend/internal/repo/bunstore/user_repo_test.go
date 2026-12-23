package bunstore

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"backend/internal/repo"
)

func TestUpdateProfileSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		nick, empty := "alice", ""
		for _, tc := range []struct {
			name         string
			nick, avatar *string
			set          string
		}{
			{"nickname", &nick, nil, "nickname = 'alice'"},
			{"clear avatar", nil, &empty, "avatar = ''"},
			{"both", &nick, &empty, "nickname = 'alice', avatar = ''"},
			{"read only", nil, nil, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// 空回查须返回 ErrNotFound，即使 UPDATE 的 RowsAffected 为零也必须先回查。
				_, err := s.Users().UpdateProfile(t.Context(), fixtureID, tc.nick, tc.avatar)
				if !errors.Is(err, repo.ErrNotFound) {
					t.Fatalf("missing profile: %v", err)
				}
				guard := "WHERE (id = '" + fixtureID.String() + "')"
				if tc.set != "" {
					q := r.take(t, 2)
					requireSQL(t, q[0], "UPDATE ", " SET "+tc.set+", updated_at = "+s.d.updatedAtExpr()+" "+guard)
					requireSQL(t, q[1], "SELECT ", guard)
				} else {
					requireSQL(t, r.take(t, 1)[0], "SELECT ", guard)
				}
			})
		}
		r.row = &singleRow{[]string{"id", "nickname"}, []driver.Value{fixtureID.String(), nick}}
		got, err := s.Users().UpdateProfile(t.Context(), fixtureID, &nick, nil)
		if err != nil || got == nil || got.ID != fixtureID || got.Nickname != nick {
			t.Fatalf("zero affected rows must still return existing user: %+v %v", got, err)
		}
		r.take(t, 2)
		r.err = errors.New("write failed")
		if _, err := s.Users().UpdateProfile(t.Context(), fixtureID, &nick, nil); err != r.err {
			t.Fatalf("update error: %v", err)
		}
		requireSQL(t, r.take(t, 1)[0], "UPDATE ") // 写失败不得继续回查
	})
}

func TestUserListAndCountFilters(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		// 预期值不调用 likePattern：验证方言渲染后仍正确转义反斜杠、% 和 _。
		like := ` ILIKE '%a\%\_b\\c%' ESCAPE '\'`
		if _, ok := s.d.(mysqlDialect); ok {
			like = ` LIKE '%a\\%\\_b\\\\c%' ESCAPE '\\'`
		}
		keyword := `a%_b\c`
		predicate := "((phone" + like + " OR email" + like + " OR nickname" + like + "))"
		for _, tc := range []struct{ keyword, status, where string }{
			{"", "", ""},
			{keyword, "", predicate},
			{"", repo.StatusDisabled, "(status = 'disabled')"},
			{keyword, repo.StatusActive, predicate + " AND (status = 'active')"},
		} {
			rows, err := s.Users().List(t.Context(), &repo.ListUsersParams{Keyword: tc.keyword, Status: tc.status, Limit: 10, Offset: 20})
			if err != nil || rows == nil || len(rows) != 0 {
				t.Fatalf("empty page: rows=%v, err=%v", rows, err)
			}
			r.row = &singleRow{[]string{"count"}, []driver.Value{int64(17)}}
			n, err := s.Users().Count(t.Context(), tc.keyword, tc.status)
			r.row = nil
			if err != nil || n != 17 {
				t.Fatalf("count: %d, err=%v", n, err)
			}
			queries := r.take(t, 2)
			requireSQL(t, withoutIdentQuotes(queries[0]), " ORDER BY created_at DESC, id DESC LIMIT 10 OFFSET 20")
			requireSQL(t, queries[1], "SELECT count(*)")
			if strings.Contains(queries[1], " LIMIT ") || strings.Contains(queries[1], " OFFSET ") {
				t.Fatalf("paginated count: %s", queries[1])
			}
			for _, q := range queries {
				filter, _, _ := strings.Cut(q, " ORDER BY ")
				_, where, _ := strings.Cut(filter, " WHERE ")
				if where != tc.where {
					t.Errorf("filter mismatch: got %s, want %s", where, tc.where)
				}
			}
		}
	})
}

func TestUserCursorSQLAndMapping(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		users := s.Users()
		if _, err := users.List(t.Context(), nil); err == nil {
			t.Fatal("expected missing params error")
		}
		if rows, err := users.List(t.Context(), &repo.ListUsersParams{}); err != nil || len(rows) != 0 {
			t.Fatalf("zero limit: %v %v", rows, err)
		}
		r.take(t, 0)
		r.row = &singleRow{
			columns: []string{"id", "nickname", "email", "status", "created_at"},
			values:  []driver.Value{otherID.String(), "alice", nil, "active", fixtureTime},
		}
		params := &repo.ListUsersParams{
			Status: repo.StatusActive, Limit: 21, Offset: 9000,
			After: &repo.UserListPosition{CreatedAt: fixtureTime, ID: fixtureID},
		}
		rows, err := users.List(t.Context(), params)
		if err != nil || len(rows) != 1 || rows[0] == nil || rows[0].ID != otherID ||
			rows[0].Email != nil || rows[0].Nickname != "alice" || !rows[0].CreatedAt.Equal(fixtureTime) {
			t.Fatalf("mapped page: %+v %v", rows, err)
		}
		q := r.take(t, 1)[0]
		bound := "((created_at, id) < ('2026-12-01 02:00:00.123456+00:00', '" + fixtureID.String() + "'))"
		if _, ok := s.d.(mysqlDialect); ok {
			bound = "((created_at < '2026-12-01 02:00:00.123456' OR (created_at = '2026-12-01 02:00:00.123456' AND id < '" + fixtureID.String() + "')))"
		}
		requireSQL(t, q, "WHERE (status = 'active') AND "+bound)
		unquoted := withoutIdentQuotes(q)
		if !strings.HasSuffix(unquoted, " ORDER BY created_at DESC, id DESC LIMIT 21") || strings.Contains(q, " OFFSET ") {
			t.Fatalf("wrong keyset order or offset: %s", q)
		}
	})
}

func TestPasswordCASRowsAffected(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		for _, n := range []int64{0, 1} {
			r.affected = n
			changed, err := s.Users().UpdatePasswordIfUnchanged(t.Context(), fixtureID, "previous", "replacement")
			if err != nil || changed != (n == 1) {
				t.Fatalf("affected=%d: changed=%v err=%v", n, changed, err)
			}
			requireSQL(t, r.take(t, 1)[0],
				"SET password_hash = 'replacement', updated_at = "+s.d.updatedAtExpr(),
				"WHERE (id = '"+fixtureID.String()+"') AND (password_hash = 'previous')")
		}
	})
}
