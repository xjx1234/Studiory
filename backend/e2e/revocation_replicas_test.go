//go:build integration

package e2e_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/repo/factory"
	"backend/internal/revocation"
	"backend/internal/session"
	"backend/internal/store"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// 每个副本独立持有连接。使用隔离的 outbox，防止 TestMain 的后台循环抢先处理任务。
type revocationReplica struct {
	db       *factory.DB
	redis    redis.UniversalClient
	sessions *session.Store
	revoker  *revocation.Revoker
}

func newRevocationReplica(t *testing.T, dsn, prefix string) *revocationReplica {
	t.Helper()
	db, err := factory.Open(t.Context(), factory.Options{Driver: e2eDBDriver, DatabaseURL: dsn, MaxConns: 2, MinConns: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	rdb, err := store.NewRedis(t.Context(), e2eApp.Cfg.RedisURL, store.RedisOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	sessions := session.NewStore(rdb, prefix, true, e2eApp.Cfg.JWTRefreshTokenTTL, false)
	return &revocationReplica{db, rdb, sessions, revocation.NewRevoker(sessions, rdb, prefix, e2eApp.Cfg.JWTAccessTokenTTL)}
}

// 在真实 SELECT 后、写 Redis 前暂停 A，让 B 完成同一任务并重建同用户、同版本的待办。
type pausedScan struct {
	repo.PendingRevocationRepo
	loaded chan uuid.UUID
	resume chan struct{}
}

func (p pausedScan) List(ctx context.Context, due time.Time, limit int) ([]*repo.PendingRevocation, error) {
	rows, err := p.PendingRevocationRepo.List(ctx, due, limit)
	if err != nil || len(rows) != 1 {
		return rows, err
	}
	p.loaded <- rows[0].RequestID
	select {
	case <-p.resume:
		return rows, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRevocationReplicas(t *testing.T) {
	dsn, closeDB, err := startE2EDatabase(t.Context(), e2eDBDriver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeDB(context.Background()) })
	t.Run("live-app-handoff", func(t *testing.T) {
		checkPasswordRevocation(t, dsn, false)
	})
	// 两个应用都已关闭，再用受控扫描复现旧任务迟到的竞态，不依赖调度先后。
	prefix := "replicas-" + uuid.NewString()
	b := newRevocationReplica(t, dsn, prefix)
	pending := b.db.Storage.PendingRevocations()
	worker := revocation.NewCompensator(pending, b.revoker)
	for _, scenario := range []string{"late-success", "late-failure", "worker-exit"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			a := newRevocationReplica(t, dsn, prefix)
			phone := uniquePhone()
			user, err := a.db.Storage.Users().Create(ctx, &repo.CreateUserParams{Phone: &phone, Nickname: "replicas", Role: repo.RoleUser})
			if err != nil {
				t.Fatal(err)
			}
			uid := user.ID.String()
			login := func() string {
				t.Helper()
				sid := session.NewSessionID()
				if err := b.sessions.Register(ctx, uid, sid); err != nil {
					t.Fatal(err)
				}
				return sid
			}
			check := func(sid string, want bool) {
				t.Helper()
				now := time.Now()
				access, err := b.sessions.CheckAccess(ctx, uid, sid, &now)
				refresh := b.sessions.Validate(ctx, uid, sid)
				if err != nil || access != want || refresh != want {
					t.Fatalf("access=%t refresh=%t want=%t err=%v", access, refresh, want, err)
				}
			}
			enqueue := func() *repo.PendingRevocation {
				t.Helper()
				task, err := pending.Upsert(ctx, user.ID, time.Now().Truncate(time.Microsecond))
				if err != nil {
					t.Fatal(err)
				}
				return task
			}
			runB := func() {
				t.Helper()
				stats := worker.ReconcileOnce(ctx)
				if stats.Err != nil || stats.Pending != 1 || stats.Revoked != 1 || stats.Failed != 0 {
					t.Fatalf("B: %+v", stats)
				}
				rows, err := pending.List(ctx, time.Now().Add(time.Hour), 0)
				if err != nil || len(rows) != 0 {
					t.Fatalf("B did not drain outbox: rows=%d err=%v", len(rows), err)
				}
			}
			old := login()
			check(old, true)
			first := enqueue()
			if scenario == "late-failure" {
				a.redis.AddHook(revocationWriteFault{sessionsKey: prefix + ":sessions:uid:" + uid, boundaryKey: prefix + ":revoke:uid:" + uid})
			}
			gate := pausedScan{a.db.Storage.PendingRevocations(), make(chan uuid.UUID, 1), make(chan struct{})}
			slow := revocation.NewCompensator(gate, a.revoker)
			slowCtx, stop := context.WithCancel(ctx)
			done := make(chan revocation.Stats, 1)
			go func() {
				defer close(done)
				done <- slow.ReconcileOnce(slowCtx)
			}()
			defer func() {
				stop()
				<-done
			}()
			select {
			case id := <-gate.loaded:
				if id != first.RequestID {
					t.Fatal("A read a different task")
				}
			case stats := <-done:
				t.Fatalf("A did not load the task: %+v", stats)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if scenario == "worker-exit" {
				stop()
				if stats := <-done; !errors.Is(stats.Err, context.Canceled) {
					t.Fatalf("A did not cancel: %+v", stats)
				}
				runB()
				check(old, false)
				return
			}
			runB()
			check(old, false)
			waitPastBoundary(t, first.BoundaryAt)
			middle := login()
			second := enqueue()
			if second.RequestID == first.RequestID || second.Version != first.Version {
				t.Fatal("expected a distinct task reusing version 1")
			}
			waitPastBoundary(t, second.BoundaryAt)
			fresh := login()
			close(gate.resume)
			stats := <-done
			if stats.Err != nil || stats.Pending != 1 || (scenario == "late-success" && stats.Revoked != 1) || (scenario == "late-failure" && stats.Failed != 1) {
				t.Fatalf("A: %+v", stats)
			}
			rows, err := pending.List(ctx, time.Now().Add(time.Hour), 0)
			if err != nil || len(rows) != 1 {
				t.Fatalf("new task missing: rows=%d err=%v", len(rows), err)
			}
			row := rows[0]
			if row.RequestID != second.RequestID || row.Attempts != 0 || row.LastAttemptAt != nil ||
				row.LastError != "" || !row.NextAttemptAt.Equal(second.NextAttemptAt) || !row.BoundaryAt.Equal(second.BoundaryAt) {
				t.Fatalf("stale completion altered new task: %+v", row)
			}
			check(middle, true)
			check(fresh, true)
			runB()
			check(middle, false)
			check(fresh, true)
			got, err := b.redis.Get(ctx, prefix+":revoke:uid:"+uid).Int64()
			if err != nil || got != second.BoundaryAt.UnixMilli() {
				t.Fatalf("unexpected final revoke boundary %d: %v", got, err)
			}
		})
	}
}
