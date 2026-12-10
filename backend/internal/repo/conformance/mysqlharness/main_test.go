//go:build integration

// Package mysqlharness 是 MySQL conformance 的最终 harness 位置（ADR 0002 决策 4）：
// 容器、迁移、共享句柄、直连句柄与并发夹具都在这里；T3-7 删除手写实现后，
// 迁移升级回放与 bun upsert 探针也随 bunstore 单实现迁入本包。
package mysqlharness_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"testing"
	"time"

	"backend/internal/repo/bunstore"
	"backend/internal/store"
	"backend/internal/testutil/integration"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/mysqldialect"
)

var (
	// testDB 是 harness 拥有的共享句柄：conformance 直连 SQL、迁移回放、
	// upsert/身份清理都复用它；bun 经 testBunDB 借用同一个 *sql.DB。
	testDB       *sql.DB
	testBunDB    *bun.DB
	testBunStore *bunstore.Store
	// testMigrationDSN 打开 multiStatements，供迁移升级回放直连（与生产迁移同款）。
	testMigrationDSN string
	// testAdmin 是 root 连接（TestMain 打开、关闭），仅用于读取 performance_schema
	// 的全局锁等待：应用账号（test）没有 PROCESS 权限，看不到其他会话的锁等待。
	testAdmin *sql.DB
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	env, err := integration.StartMySQL(ctx) // 容器与 migrations 均已就绪
	if err != nil {
		log.Fatalf("start mysql: %v", err)
	}
	testMigrationDSN = env.MigrationDSN

	testAdmin, err = sql.Open("mysql", env.AdminDSN)
	if err != nil {
		env.Close(ctx)
		log.Fatalf("open admin connection: %v", err)
	}
	if err := testAdmin.PingContext(ctx); err != nil {
		_ = testAdmin.Close()
		env.Close(ctx)
		log.Fatalf("ping admin connection: %v", err)
	}

	db, err := store.NewMySQL(ctx, env.DSN, store.MySQLOptions{MaxOpenConns: 4}, nil)
	if err != nil {
		_ = testAdmin.Close()
		env.Close(ctx)
		log.Fatalf("connect mysql: %v", err)
	}
	testDB = db
	testBunDB = bun.NewDB(db, mysqldialect.New())
	// bun 句柄由 harness 自己打开、自己关闭；borrowed Store 不拥有句柄。
	testBunStore = bunstore.NewBorrowed(testBunDB, bunstore.MySQL())

	code := m.Run()

	_ = testBunDB.Close() // 关闭共享池（testDB 同一句柄）；testAdmin 是独立连接
	_ = testAdmin.Close()
	env.Close(ctx)
	os.Exit(code)
}

// uniquePhone 生成 137 号段的 11 位数字手机号，避开用例里的固定 138/139 号段。
func uniquePhone() string {
	id := uuid.New()
	return fmt.Sprintf("137%08d", binary.BigEndian.Uint32(id[:4])%100000000)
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
		`SELECT id FROM users WHERE id IN (?, ?) ORDER BY id FOR UPDATE`,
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

// pollLockWaiters 轮询 performance_schema，直到至少 want 个事务在等锁；
// 必须用引擎自己的等待来源，固定 sleep 会与查询规划、连接建立产生竞态。
func pollLockWaiters(ctx context.Context, want int) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		err := testAdmin.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT REQUESTING_ENGINE_TRANSACTION_ID)
			  FROM performance_schema.data_lock_waits`).Scan(&n)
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

func mysqlColumnText(column string) string { return "CAST(" + column + " AS CHAR)" }
