//go:build integration

// Package pgharness 是 PG conformance 的最终 harness 位置（ADR 0002 决策 4）：
// 容器、迁移、直连句柄与并发夹具都在这里，不再放在实现包内。
// 过渡期同一数据库上双跑 legacy（repo/pg）与 bun；删除 repo/pg 时只移除 legacy 侧。
package pgharness_test

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"testing"
	"time"

	"backend/internal/repo/bunstore"
	"backend/internal/repo/pg"
	"backend/internal/testutil/integration"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

var (
	testStore    *pg.Store
	testBunDB    *bun.DB
	testBunStore *bunstore.Store
	// testDB 供共享 conformance 夹具直连 SQL；StartPostgres 内部的迁移句柄
	// 已被 ApplyMigrations 关闭，不能复用。
	testDB *sql.DB
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	env, err := integration.StartPostgres(ctx) // 容器与 migrations 均已就绪
	if err != nil {
		log.Fatalf("start postgres: %v", err)
	}

	testStore = pg.NewStore(env.Pool)

	testDB, err = sql.Open("pgx", env.DSN)
	if err != nil {
		env.Close(ctx)
		log.Fatalf("open conformance connection: %v", err)
	}

	bunSQL, err := sql.Open("pgx", env.DSN)
	if err != nil {
		_ = testDB.Close()
		env.Close(ctx)
		log.Fatalf("open bun connection: %v", err)
	}
	testBunDB = bun.NewDB(bunSQL, pgdialect.New())
	// 过渡期 bun 侧仍接 legacy（组合 Storage 的 Ping/Close 语义与生产一致）；
	// T2-4 切单池后 New 不再接收 legacy。
	testBunStore = bunstore.New(testBunDB, testStore, bunstore.Postgres())

	code := m.Run()

	// testBunStore.Close 经 legacy 关闭 env.Pool；env.Close 里 Pool.Close 幂等，随后终止容器。
	testBunStore.Close()
	_ = testDB.Close()
	env.Close(ctx)
	os.Exit(code)
}

// blockConformanceUsers 在独立事务中锁住给定用户行，返回释放函数。
func blockConformanceUsers(ctx context.Context, ids ...uuid.UUID) (func() error, error) {
	if len(ids) != 2 {
		return nil, fmt.Errorf("block users: want 2 ids, got %d", len(ids))
	}
	tx, err := testDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id::text FROM users WHERE id::text IN ($1, $2) ORDER BY id FOR UPDATE`,
		ids[0].String(), ids[1].String())
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = tx.Rollback()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx.Rollback, nil
}

// pollLockWaiters 轮询 pg_locks，直到至少 want 个会话在等锁；
// 必须用引擎自己的等待来源，固定 sleep 会与查询规划、连接建立产生竞态。
// pg_locks 是实例级的，走 testDB 而不经 pg.Store.Pool()：harness 在删除
// repo/pg 后仅剩 legacy subtest 被移除，此处不能依赖实现包。
func pollLockWaiters(ctx context.Context, want int) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		err := testDB.QueryRowContext(ctx,
			`SELECT COUNT(DISTINCT pid) FROM pg_locks WHERE NOT granted`).Scan(&n)
		if err == nil && n >= want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d lock waiters: last count = %d, err = %v", want, n, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for lock waiters: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func pgColumnText(column string) string { return column + "::text" }
