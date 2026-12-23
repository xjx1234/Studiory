package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/repo"
	"backend/internal/revocation"

	"github.com/redis/go-redis/v9"
)

// 模拟仓储已收到取消、但尚未完成收尾的窗口。使用真实补偿循环的 Done 信号。
type drainingPending struct {
	repo.PendingRevocationRepo
	entered, canceled, release chan struct{}
}

func (p drainingPending) List(ctx context.Context, _ time.Time, _ int) ([]*repo.PendingRevocation, error) {
	close(p.entered)
	<-ctx.Done()
	close(p.canceled)
	<-p.release
	return nil, ctx.Err()
}

type closeProbeStore struct {
	repo.Storage
	closed bool
}

func (s *closeProbeStore) Close() { s.closed = true }

type closeProbeRedis struct {
	redis.UniversalClient
	closed bool
}

func (r *closeProbeRedis) Close() error {
	r.closed = true
	return nil
}

func TestShutdownWaitsForInFlightCompensator(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := drainingPending{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
		worker := revocation.NewCompensator(p, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		db, rdb := &closeProbeStore{}, &closeProbeRedis{}
		a := &App{Store: db, Redis: rdb, cancelReconcile: cancel, reconcileDone: worker.Done()}
		go worker.Run(ctx)
		<-p.entered
		done := make(chan error, 1)
		go func() {
			done <- a.Shutdown(context.Background())
		}()
		synctest.Wait()
		select {
		case <-p.canceled:
		default:
			t.Error("shutdown did not cancel the active scan")
		}
		if db.closed || rdb.closed {
			t.Error("DB/Redis closed before the compensator returned")
		}
		close(p.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		select {
		case <-worker.Done():
		default:
			t.Error("shutdown returned before compensator exit")
		}
		if !db.closed || !rdb.closed {
			t.Error("resources not closed after compensator exit")
		}
	})
}

func TestShutdownReportsStalledCompensator(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, rdb := &closeProbeStore{}, &closeProbeRedis{}
		a := &App{Store: db, Redis: rdb, reconcileDone: make(chan struct{})}
		if err := a.Shutdown(t.Context()); err == nil {
			t.Fatal("expected compensator timeout to propagate")
		}
		if !db.closed || !rdb.closed {
			t.Fatal("timeout skipped resource cleanup")
		}
	})
}
