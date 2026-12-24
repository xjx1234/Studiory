package bunstore

import (
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"backend/internal/repo"
)

func TestTodoPatchSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		title, done := "keep", false
		todos := s.Todos()
		guard := "WHERE (id = '" + fixtureID.String() + "') AND (user_id = '" + otherID.String() + "')"
		for _, tc := range []struct {
			title *string
			done  *bool
			set   string
		}{
			{nil, nil, ""},
			{&title, nil, ", title = 'keep'"},
			{nil, &done, ", done = FALSE"},
			{&title, &done, ", title = 'keep', done = FALSE"},
		} {
			_, err := todos.Update(t.Context(), fixtureID, otherID, tc.title, tc.done)
			if !errors.Is(err, repo.ErrNotFound) {
				t.Fatalf("missing todo: %v", err)
			}
			q := r.take(t, 2)
			requireSQL(t, q[0], "UPDATE ", " SET updated_at = "+s.d.updatedAtExpr()+tc.set+" "+guard)
			requireSQL(t, q[1], "SELECT ", guard)
		}
		// MySQL no-op 写入可返回 0 行；实体是否存在取决于回查。
		updated := fixtureTime.Add(time.Minute)
		r.row = &singleRow{
			columns: []string{"id", "user_id", "title", "done", "created_at", "updated_at"},
			values:  []driver.Value{fixtureID.String(), otherID.String(), title, true, fixtureTime, updated},
		}
		got, err := todos.Update(t.Context(), fixtureID, otherID, &title, nil)
		if err != nil || got == nil || got.ID != fixtureID || got.UserID != otherID || got.Title != title ||
			!got.Done || !got.CreatedAt.Equal(fixtureTime) || !got.UpdatedAt.Equal(updated) {
			t.Fatalf("readback: %+v err=%v", got, err)
		}
		r.take(t, 2)
		r.err = errors.New("update failed")
		if _, err := todos.Update(t.Context(), fixtureID, otherID, nil, &done); err != r.err {
			t.Fatalf("lost update error: %v", err)
		}
		requireSQL(t, r.take(t, 1)[0], "UPDATE ", guard)
	})
}

func TestTodoDeleteSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		todos := s.Todos()
		guard := "WHERE (id = '" + fixtureID.String() + "') AND (user_id = '" + otherID.String() + "')"
		if err := todos.Delete(t.Context(), fixtureID, otherID); !errors.Is(err, repo.ErrNotFound) {
			t.Fatalf("zero-row delete: %v", err)
		}
		requireSQL(t, r.take(t, 1)[0], "DELETE ", guard)
		r.affected = 1
		if err := todos.Delete(t.Context(), fixtureID, otherID); err != nil {
			t.Fatal(err)
		}
		r.take(t, 1)
	})
}

func TestTodoListSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		CheckOwnedListSQL(t, s, r, s.Todos())
	})
}
