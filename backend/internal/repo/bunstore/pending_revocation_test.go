package bunstore

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRevocationSnapshotAndBatchSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		ctx := t.Context()
		pending := s.PendingRevocations()
		r.row = &singleRow{[]string{"total", "due"}, []driver.Value{int64(170), int64(150)}}
		total, due, err := pending.Counts(ctx, fixtureTime)
		if err != nil || total != 170 || due != 150 {
			t.Fatalf("Counts: %d/%d, err=%v", total, due, err)
		}
		q := r.take(t, 1)[0]
		requireSQL(t, q, "SELECT COUNT(*), COUNT(CASE WHEN next_attempt_at <= '2026-12-01 02:00:00.123456", "THEN 1 END)", "pending_session_revocations")
		if strings.Contains(q, " WHERE ") || strings.Contains(q, " LIMIT ") {
			t.Fatalf("snapshot excludes deferred tasks or is capped: %s", q)
		}
		last := fixtureTime.Add(-time.Minute)
		r.row = &singleRow{
			columns: []string{"user_id", "request_id", "version", "attempts", "last_error", "last_attempt_at", "next_attempt_at"},
			values:  []driver.Value{fixtureID.String(), otherID.String(), int64(3), int64(2), "retry", last, fixtureTime},
		}
		rows, err := pending.List(ctx, fixtureTime, 100)
		if err != nil || len(rows) != 1 {
			t.Fatalf("List: %+v %v", rows, err)
		}
		row := rows[0]
		if row.UserID != fixtureID || row.RequestID != otherID || row.Version != 3 || row.Attempts != 2 ||
			row.LastError != "retry" || row.LastAttemptAt == nil || !row.LastAttemptAt.Equal(last) || !row.NextAttemptAt.Equal(fixtureTime) {
			t.Fatalf("task: %+v", row)
		}
		q = r.take(t, 1)[0]
		requireSQL(t, withoutIdentQuotes(q), "WHERE (next_attempt_at <= '2026-12-01 02:00:00.123456", "ORDER BY next_attempt_at ASC, requested_at ASC LIMIT 100")
		r.row = nil
		if _, err := pending.List(ctx, fixtureTime, 0); err != nil {
			t.Fatal(err)
		}
		if q := r.take(t, 1)[0]; strings.Contains(q, " LIMIT ") {
			t.Fatalf("unexpected limit: %s", q)
		}
		r.err = errors.New("read failed")
		if _, _, err := pending.Counts(ctx, fixtureTime); err != r.err {
			t.Fatalf("lost counts error: %v", err)
		}
		if _, err := pending.List(ctx, fixtureTime, 1); err != r.err {
			t.Fatalf("lost list error: %v", err)
		}
	})
}

func TestRevocationTaskIdentitySQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		ctx := t.Context()
		pending := s.PendingRevocations()
		// 旧任务影响 0 行不算失败，但两个写入都必须限定 user_id + request_id。
		if err := pending.RecordAttempt(ctx, fixtureID, otherID, "retry", fixtureTime, fixtureTime.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := pending.Delete(ctx, fixtureID, otherID); err != nil {
			t.Fatal(err)
		}
		q := r.take(t, 2)
		guard := "WHERE (user_id = '" + fixtureID.String() + "') AND (request_id = '" + otherID.String() + "')"
		requireSQL(t, q[0], "UPDATE ", "attempts = attempts + 1",
			"last_attempt_at = '2026-12-01 02:00:00.123456", "next_attempt_at = '2026-12-01 02:01:00.123456", "last_error = 'retry'", guard)
		requireSQL(t, q[1], "DELETE ", guard)
	})
}

func TestRevocationUpsertSQL(t *testing.T) {
	eachDialect(t, func(t *testing.T, s *Store, r *recorder) {
		// 用与插入参数不同的 request_id 和 version，验证实际返回数据库回查值。
		r.row = &singleRow{
			columns: []string{"user_id", "request_id", "version", "boundary_at", "requested_at", "next_attempt_at"},
			values:  []driver.Value{fixtureID.String(), otherID.String(), int64(7), fixtureTime, fixtureTime, fixtureTime},
		}
		pending := s.PendingRevocations()
		task, err := pending.Upsert(t.Context(), fixtureID, fixtureTime)
		if err != nil || task == nil || task.UserID != fixtureID || task.RequestID != otherID || task.Version != 7 ||
			!task.BoundaryAt.Equal(fixtureTime) || !task.RequestedAt.Equal(fixtureTime) ||
			!task.NextAttemptAt.Equal(fixtureTime) || task.LastAttemptAt != nil || task.LastError != "" {
			t.Fatalf("upsert result: %+v err=%v", task, err)
		}
		var insert string
		if _, ok := s.d.(mysqlDialect); ok {
			q := r.take(t, 2)
			insert = q[0]
			requireSQL(t, insert, "ON DUPLICATE KEY UPDATE request_id = VALUES(request_id)", "version = version + 1",
				"boundary_at = VALUES(boundary_at)", "next_attempt_at = VALUES(next_attempt_at)")
			requireSQL(t, q[1], "SELECT ", "WHERE (user_id = '"+fixtureID.String()+"')")
		} else {
			insert = r.take(t, 1)[0]
			requireSQL(t, insert, "ON CONFLICT (user_id) DO UPDATE SET request_id = EXCLUDED.request_id", "version = pr.version + 1",
				"boundary_at = EXCLUDED.boundary_at", "next_attempt_at = EXCLUDED.next_attempt_at", "RETURNING *")
		}
		requireSQL(t, insert, "pending_session_revocations", "2026-12-01 02:00:00.123456", "attempts = 0", "last_attempt_at = NULL", "last_error = NULL")
		r.err = errors.New("insert failed")
		if _, err := pending.Upsert(t.Context(), fixtureID, fixtureTime); err != r.err {
			t.Fatalf("lost upsert error: %v", err)
		}
		requireSQL(t, r.take(t, 1)[0], "INSERT ")
	})
}
