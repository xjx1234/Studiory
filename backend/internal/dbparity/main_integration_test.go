//go:build integration

package dbparity

import (
	"context"
	"database/sql"
	"log"
	"os"
	"testing"

	"backend/internal/testutil/integration"
)

// 结构对齐与行为断言共用一对容器：每个用例各起一对容器的墙钟成本不可接受
// （MySQL 8.4 初始化就要 60-90s），TestMain 顺序启动一次，
// 各用例只在数据层做准备与清理。
var (
	pgEnv *integration.Postgres
	myEnv *integration.MySQL
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	var err error
	pgEnv, err = integration.StartPostgres(ctx)
	if err != nil {
		log.Fatalf("start postgres: %v", err)
	}
	// 顺序启动：两个容器并发初始化在 2 vCPU runner 上会互相拖慢，
	// 顺序的墙钟时间反而更稳（PG ~30s + MySQL ~60-90s）。
	myEnv, err = integration.StartMySQL(ctx)
	if err != nil {
		pgEnv.Close(ctx)
		log.Fatalf("start mysql: %v", err)
	}

	code := m.Run()

	myEnv.Close(ctx)
	pgEnv.Close(ctx)
	os.Exit(code)
}

func openPG(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", pgEnv.DSN)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openMySQL(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", myEnv.MigrationDSN)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
