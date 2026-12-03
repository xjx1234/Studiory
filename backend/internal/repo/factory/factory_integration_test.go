//go:build integration

package factory

import (
	"context"
	"testing"
	"time"

	"backend/internal/testutil/integration"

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

	if opened.Storage == nil || opened.PGPool == nil || opened.SQLDB != nil {
		t.Fatalf("postgres handles = storage:%v pool:%v sqldb:%v", opened.Storage != nil, opened.PGPool != nil, opened.SQLDB != nil)
	}
	poolCfg := opened.PGPool.Config()
	if poolCfg.MaxConns != 3 || poolCfg.MinConns != 1 {
		t.Fatalf("pool conns = max %d min %d, want 3/1", poolCfg.MaxConns, poolCfg.MinConns)
	}
	if poolCfg.MaxConnIdleTime != opts.ConnMaxIdleTime || poolCfg.MaxConnLifetime != opts.ConnMaxLifetime {
		t.Fatalf("pool idle/life = %s/%s, want %s/%s",
			poolCfg.MaxConnIdleTime, poolCfg.MaxConnLifetime, opts.ConnMaxIdleTime, opts.ConnMaxLifetime)
	}
	if got := poolCfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "250" {
		t.Fatalf("statement_timeout = %q, want 250", got)
	}
	if err := opened.Storage.Ping(ctx); err != nil {
		t.Fatalf("storage ping: %v", err)
	}

	opened.Close()
	if err := opened.PGPool.Ping(ctx); err == nil {
		t.Fatal("pool ping after Close: expected error")
	}

	defaulted, err := Open(ctx, Options{DatabaseURL: env.DSN}, zap.NewNop())
	if err != nil {
		t.Fatalf("open with empty driver: %v", err)
	}
	t.Cleanup(defaulted.Close)
	if defaulted.PGPool == nil || defaulted.SQLDB != nil {
		t.Fatal("empty driver should default to postgres")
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
