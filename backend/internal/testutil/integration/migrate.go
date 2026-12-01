//go:build integration

package integration

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	mysqlmigrate "github.com/golang-migrate/migrate/v4/database/mysql"
	pgxmigrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	_ "github.com/jackc/pgx/v5/stdlib" // 注册 database/sql 驱动 "pgx"，供调用方 sql.Open
)

// ApplyMigrations 用与生产（migrate/migrate:v4.17.0 容器）相同的 golang-migrate
// 引擎把 dir 下的完整迁移链应用到 db，并维护 schema_migrations 版本表。
//
// db 由本函数在结束时关闭（migrate 驱动会关闭底层连接池），调用方不得复用。
// driver 支持 "postgres"（pgx/v5 驱动）与 "mysql"。MySQL 的 DSN 必须带
// multiStatements=true：驱动对单个迁移文件只做一次 Exec，而 CLI 的 URL 形式会
// 自动打开该选项，WithInstance 不会。
func ApplyMigrations(db *sql.DB, driver, dir string) error {
	if _, err := os.Stat(dir); err != nil {
		_ = db.Close()
		return fmt.Errorf("migrations dir %q unavailable: %w", dir, err)
	}

	var (
		dbDriver database.Driver
		err      error
	)
	switch driver {
	case "postgres":
		dbDriver, err = pgxmigrate.WithInstance(db, &pgxmigrate.Config{})
	case "mysql":
		dbDriver, err = mysqlmigrate.WithInstance(db, &mysqlmigrate.Config{})
	default:
		_ = db.Close()
		return fmt.Errorf("unsupported migration driver %q (want postgres or mysql)", driver)
	}
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("open %s migration driver: %w", driver, err)
	}

	src, err := iofs.New(os.DirFS(dir), ".")
	if err != nil {
		_ = dbDriver.Close()
		return fmt.Errorf("load migrations from %q: %w", dir, err)
	}

	m, err := migrate.NewWithInstance("iofs", src, driver, dbDriver)
	if err != nil {
		_ = src.Close()
		_ = dbDriver.Close()
		return fmt.Errorf("init migrator: %w", err)
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply migrations from %q: %w", dir, err)
	}
	return nil
}

// MigrationsDir 返回 backend/migrations 绝对路径。
func MigrationsDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "migrations"
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "migrations"))
}
