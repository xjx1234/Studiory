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

	if opened.Storage == nil || opened.SQLDB == nil {
		t.Fatalf("postgres handles = storage:%v sqldb:%v",
			opened.Storage != nil, opened.SQLDB != nil)
	}
	if got := opened.SQLDB.Stats().MaxOpenConnections; got != opts.MaxConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, opts.MaxConns)
	}

	// statement_timeout 在单池 database/sql 句柄上必须生效。
	assertStatementTimeout(t, func() error {
		_, err := opened.SQLDB.ExecContext(ctx, "SELECT pg_sleep(1)")
		return err
	})

	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	opened.Close()
	if err := opened.SQLDB.PingContext(ctx); err == nil {
		t.Fatal("postgres pool ping after Close: expected error")
	}

	// T2-4 验收：DB_MAX_CONNS=1 可启动（单池不再有双池下限约束）。
	single, err := Open(ctx, Options{Driver: DriverPostgres, DatabaseURL: env.DSN, MaxConns: 1}, zap.NewNop())
	if err != nil {
		t.Fatalf("open postgres with MaxConns=1: %v", err)
	}
	t.Cleanup(single.Close)
	if got := single.SQLDB.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxConns=1 MaxOpenConnections = %d, want 1", got)
	}
	if err := single.Storage.Ping(ctx); err != nil {
		t.Fatalf("MaxConns=1 storage ping: %v", err)
	}

	defaulted, err := Open(ctx, Options{DatabaseURL: env.DSN, MaxConns: 2}, zap.NewNop())
	if err != nil {
		t.Fatalf("open with empty driver: %v", err)
	}
	t.Cleanup(defaulted.Close)
	if defaulted.SQLDB == nil {
		t.Fatal("empty driver should default to postgres")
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

	if opened.Storage == nil || opened.SQLDB == nil {
		t.Fatalf("mysql handles = storage:%v sqldb:%v", opened.Storage != nil, opened.SQLDB != nil)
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
