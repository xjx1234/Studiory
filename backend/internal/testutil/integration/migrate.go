//go:build integration

package integration

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	mysqlmigrate "github.com/golang-migrate/migrate/v4/database/mysql"
	postgresmigrate "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	_ "github.com/lib/pq" // 注册 database/sql 驱动 "postgres"，供调用方 sql.Open
)

// ApplyMigrations 用与生产（migrate/migrate:v4.17.0 容器）相同的 golang-migrate
// 引擎把 fsys 中 root 目录下的完整迁移链应用到 db，维护 schema_migrations 版本表，
// 并在结束时断言版本表可见且正确：dirty=false、version 等于目录中的最新版本。
//
// PG 走 database/postgres（部署侧 `migrate -database postgres://` 用的同一驱动）：
// 整文件一次 ExecContext，多语句由 lib/pq 的简单查询协议承载；不启用
// x-multi-statement——它会把文件拆成逐句执行（非原子），与生产行为相反。
// MySQL 走 database/mysql，同样整文件一次 Exec，DSN 必须带 multiStatements=true
// （CLI 的 URL 形式自动打开该选项，WithInstance 不会）。
//
// db 由本函数在结束时关闭（migrate 驱动会关闭底层连接池），调用方不得复用。
func ApplyMigrations(db *sql.DB, driver string, fsys fs.FS, root string) error {
	m, err := openMigrator(db, driver, fsys, root)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply migrations from %q: %w", root, err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	latest, err := LatestVersion(fsys, root)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("schema_migrations version %d is dirty after Up", version)
	}
	if version != latest {
		return fmt.Errorf("schema_migrations version = %d, want latest migration %d", version, latest)
	}
	return nil
}

// ApplyMigrationsTo 从当前版本向上应用到 target 为止（等价于 migrate CLI 的
// `migrate up <target>`）：不会越过 target，也绝不向下迁移——当前版本高于
// target 时直接报错，而不是像 m.Migrate 那样回退。供行为回放测试构造
// 「停在修复迁移之前的老库」：先迁到旧版本、写入存量脏数据，再用
// ApplyMigrations 续跑到 HEAD。
//
// 断言与 ApplyMigrations 同款：dirty=false、version == target；
// db 同样在结束时关闭，调用方不得复用。
func ApplyMigrationsTo(db *sql.DB, driver string, fsys fs.FS, root string, target uint) error {
	m, err := openMigrator(db, driver, fsys, root)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()

	curVersion, curDirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		curVersion, curDirty, err = 0, false, nil // 空库，从 nil 版本起迁移
	}
	if err != nil {
		return fmt.Errorf("read current schema version: %w", err)
	}
	if curDirty {
		return fmt.Errorf("schema_migrations version %d is dirty before migrating to %d", curVersion, target)
	}
	if curVersion > target {
		return fmt.Errorf("schema version %d is ahead of target %d; ApplyMigrationsTo only migrates up", curVersion, target)
	}

	if curVersion < target {
		if err := m.Migrate(target); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			return fmt.Errorf("migrate %q to version %d: %w", root, target, err)
		}
	}

	version, dirty, err := m.Version()
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if dirty {
		return fmt.Errorf("schema_migrations version %d is dirty after Migrate(%d)", version, target)
	}
	if version != target {
		return fmt.Errorf("schema_migrations version = %d, want target %d", version, target)
	}
	return nil
}

// openMigrator 按 driver 组装 golang-migrate 实例；失败时负责关闭 db。
func openMigrator(db *sql.DB, driver string, fsys fs.FS, root string) (*migrate.Migrate, error) {
	var (
		dbDriver database.Driver
		err      error
	)
	switch driver {
	case "postgres":
		dbDriver, err = postgresmigrate.WithInstance(db, &postgresmigrate.Config{})
	case "mysql":
		dbDriver, err = mysqlmigrate.WithInstance(db, &mysqlmigrate.Config{})
	default:
		_ = db.Close()
		return nil, fmt.Errorf("unsupported migration driver %q (want postgres or mysql)", driver)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s migration driver: %w", driver, err)
	}

	src, err := iofs.New(fsys, root)
	if err != nil {
		_ = dbDriver.Close()
		return nil, fmt.Errorf("load migrations from %q: %w", root, err)
	}

	m, err := migrate.NewWithInstance("iofs", src, driver, dbDriver)
	if err != nil {
		_ = src.Close()
		_ = dbDriver.Close()
		return nil, fmt.Errorf("init migrator: %w", err)
	}
	return m, nil
}

// LatestVersion 返回 fsys 中 root 目录（不含子目录）里 .up.sql 文件名前缀的最大版本号。
func LatestVersion(fsys fs.FS, root string) (uint, error) {
	var (
		latest uint
		found  bool
	)
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			return nil
		}
		prefix, _, _ := strings.Cut(name, "_")
		v, err := strconv.ParseUint(prefix, 10, 64)
		if err != nil {
			return fmt.Errorf("migration %s: version prefix %q is not numeric: %w", p, prefix, err)
		}
		if uint(v) > latest {
			latest = uint(v)
		}
		found = true
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("scan migrations in %q: %w", root, err)
	}
	if !found {
		return 0, fmt.Errorf("no *.up.sql migrations under %q", root)
	}
	return latest, nil
}
