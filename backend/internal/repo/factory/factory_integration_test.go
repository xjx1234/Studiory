//go:build integration

package factory

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/testutil/integration"

	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
)

// 两个用例分开命名，CI 分别用 -run 过滤到各自的 PG/MySQL 步骤，便于失败定位；
// 两个步骤是独立的 go test 进程，仍会各自启动一次容器，若后续在意启动开销可再合并。

func TestFactoryPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	env, err := integration.StartPostgres(ctx)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		env.Close(cleanupCtx)
	})

	opts := Options{
		Driver:           DriverPostgres,
		DatabaseURL:      env.DSN,
		MaxConns:         3,
		MinConns:         1,
		ConnMaxIdleTime:  2 * time.Minute,
		ConnMaxLifetime:  10 * time.Minute,
		StatementTimeout: 250 * time.Millisecond,
	}
	opened, err := Open(ctx, opts, zap.NewNop())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}

	if opened.Storage == nil || opened.PGPool == nil || opened.SQLDB == nil {
		t.Fatalf("postgres handles = storage:%v pool:%v sqldb:%v",
			opened.Storage != nil, opened.PGPool != nil, opened.SQLDB != nil)
	}
	// MaxConns=3 时切分为 bun 2 / legacy 1。
	poolCfg := opened.PGPool.Config()
	if poolCfg.MaxConns != 1 || poolCfg.MinConns != 0 {
		t.Fatalf("legacy pool conns = max %d min %d, want 1/0", poolCfg.MaxConns, poolCfg.MinConns)
	}
	if poolCfg.MaxConnIdleTime != opts.ConnMaxIdleTime || poolCfg.MaxConnLifetime != opts.ConnMaxLifetime {
		t.Fatalf("legacy pool idle/life = %s/%s, want %s/%s",
			poolCfg.MaxConnIdleTime, poolCfg.MaxConnLifetime, opts.ConnMaxIdleTime, opts.ConnMaxLifetime)
	}
	if got := poolCfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "250" {
		t.Fatalf("legacy statement_timeout = %q, want 250", got)
	}
	if got := opened.SQLDB.Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("bun MaxOpenConnections = %d, want 2", got)
	}
	if total := int(poolCfg.MaxConns) + opened.SQLDB.Stats().MaxOpenConnections; total != opts.MaxConns {
		t.Fatalf("pool budget total = %d, want %d", total, opts.MaxConns)
	}

	// statement_timeout 在 database/sql（bun 主池）与 pgxpool（legacy 池）都必须生效。
	assertStatementTimeout(t, func() error {
		_, err := opened.SQLDB.ExecContext(ctx, "SELECT pg_sleep(1)")
		return err
	})
	assertStatementTimeout(t, func() error {
		_, err := opened.PGPool.Exec(ctx, "SELECT pg_sleep(1)")
		return err
	})

	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	opened.Close()
	if err := opened.PGPool.Ping(ctx); err == nil {
		t.Fatal("legacy pool ping after Close: expected error")
	}
	if err := opened.SQLDB.PingContext(ctx); err == nil {
		t.Fatal("bun pool ping after Close: expected error")
	}

	defaulted, err := Open(ctx, Options{DatabaseURL: env.DSN, MaxConns: 2}, zap.NewNop())
	if err != nil {
		t.Fatalf("open with empty driver: %v", err)
	}
	t.Cleanup(defaulted.Close)
	if defaulted.PGPool == nil || defaulted.SQLDB == nil {
		t.Fatal("empty driver should default to postgres with dual pools")
	}
}

func assertStatementTimeout(t *testing.T, exec func() error) {
	t.Helper()
	err := exec()
	if err == nil {
		t.Fatal("expected statement timeout, got nil")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("expected PostgreSQL 57014 query_canceled, got %v", err)
	}
}

func TestFactoryMySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	env, err := integration.StartMySQL(ctx)
	if err != nil {
		t.Fatalf("start mysql: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		env.Close(cleanupCtx)
	})

	opened, err := Open(ctx, Options{
		Driver:          DriverMySQL,
		DatabaseURL:     env.DSN,
		MaxConns:        3,
		MinConns:        1,
		ConnMaxIdleTime: 2 * time.Minute,
		ConnMaxLifetime: 10 * time.Minute,
	}, zap.NewNop())
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}

	if opened.Storage == nil || opened.SQLDB == nil || opened.PGPool != nil {
		t.Fatalf("mysql handles = storage:%v sqldb:%v pool:%v", opened.Storage != nil, opened.SQLDB != nil, opened.PGPool != nil)
	}
	if got := opened.SQLDB.Stats().MaxOpenConnections; got != 3 {
		t.Fatalf("MaxOpenConnections = %d, want 3", got)
	}
	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	opened.Close()
	if err := opened.SQLDB.PingContext(ctx); err == nil {
		t.Fatal("db ping after Close: expected error")
	}
}
