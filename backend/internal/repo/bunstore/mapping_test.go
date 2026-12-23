package bunstore

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestWrapErr(t *testing.T) {
	pg := &pgconn.PgError{Code: "23505"}
	my := &mysql.MySQLError{Number: 1062}
	other := errors.New("other")
	for _, tc := range []struct {
		d        Dialect
		in, want error
	}{
		{Postgres(), pg, repo.ErrAlreadyExists}, {MySQL(), my, repo.ErrAlreadyExists},
		{Postgres(), my, my}, {MySQL(), pg, pg},
		{Postgres(), sql.ErrNoRows, repo.ErrNotFound}, {MySQL(), sql.ErrNoRows, repo.ErrNotFound},
		{Postgres(), other, other}, {MySQL(), other, other},
	} {
		for _, in := range []error{tc.in, fmt.Errorf("scan: %w", tc.in)} {
			want := tc.want
			// 普通错误原样返回，保留外层上下文。
			if tc.in == tc.want {
				want = in
			}
			if got := wrapErr(tc.d, in); got != want {
				t.Errorf("%T: wrapErr(%v)=%v, want %v", tc.d, in, got, want)
			}
		}
	}
}

func TestUserMapping(t *testing.T) {
	phone, email, hash := "contact", "user@example.test", "fixture"
	row := userRow{
		ID: fixtureID, Phone: &phone, Email: &email, PasswordHash: &hash,
		Nickname: "alice", Avatar: "avatar", Role: repo.RoleUser, Status: repo.StatusDisabled,
		CreatedAt: fixtureTime, UpdatedAt: fixtureTime.Add(time.Minute),
	}
	want := repo.User{
		ID: fixtureID, Phone: &phone, Email: &email, PasswordHash: &hash,
		Nickname: "alice", Avatar: "avatar", Role: repo.RoleUser, Status: repo.StatusDisabled,
		CreatedAt: fixtureTime, UpdatedAt: fixtureTime.Add(time.Minute),
	}
	if got := row.toRepo(); !reflect.DeepEqual(got, &want) {
		t.Fatalf("user mapping: got %+v, want %+v", got, want)
	}
	if got := (&userRow{}).toRepo(); got.Phone != nil || got.Email != nil || got.PasswordHash != nil {
		t.Fatal("null user fields must stay nil")
	}
}

func TestOAuthMapping(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		r.row = &singleRow{
			columns: []string{"id", "user_id", "provider", "open_id", "created_at"},
			values:  []driver.Value{fixtureID.String(), otherID.String(), "apple", "subject", fixtureTime},
		}
		got, err := s.OAuth().GetOAuth(t.Context(), "apple", "subject")
		if err != nil || got == nil || got.ID != fixtureID || got.UserID != otherID ||
			got.Provider != "apple" || got.OpenID != "subject" || !got.CreatedAt.Equal(fixtureTime) {
			t.Fatalf("OAuth: %+v %v", got, err)
		}
		requireSQL(t, r.take(t, 1)[0], "WHERE (provider = 'apple') AND (open_id = 'subject')")
		r.row = nil
		if _, err := s.OAuth().GetOAuth(t.Context(), "apple", "missing"); !errors.Is(err, repo.ErrNotFound) {
			t.Fatalf("missing identity: %v", err)
		}
	})
}
