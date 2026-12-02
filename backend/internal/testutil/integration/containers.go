//go:build integration

// Package integration 提供 E2E / 集成测试共用的 testcontainers 启动与迁移工具。
package integration

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"backend/internal/config"
	"backend/migrations"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Postgres 封装临时 PostgreSQL 容器。
type Postgres struct {
	DSN       string
	Pool      *pgxpool.Pool
	container *postgres.PostgresContainer
}

// StartPostgres 启动 PostgreSQL 16 并执行 migrations。
func StartPostgres(ctx context.Context) (*Postgres, error) {
	container, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("app_e2e"),
		postgres.WithUsername("test"),
		postgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres: %w", err)
	}

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("postgres dsn: %w", err)
	}

	migDB, err := sql.Open("postgres", dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("open migration connection: %w", err)
	}
	if err := ApplyMigrations(migDB, "postgres", migrations.FS, "."); err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("apply migrations: %w", err)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("postgres pool: %w", err)
	}

	return &Postgres{DSN: dsn, Pool: pool, container: container}, nil
}

// MustStartPostgres 同 StartPostgres，失败时终止测试。
func MustStartPostgres(ctx context.Context, t *testing.T) *Postgres {
	t.Helper()
	p, err := StartPostgres(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *Postgres) Close(ctx context.Context) {
	if p == nil {
		return
	}
	if p.Pool != nil {
		p.Pool.Close()
	}
	if p.container != nil {
		_ = p.container.Terminate(ctx)
	}
}

// MySQL 封装临时 MySQL 容器（迁移链已应用）。
// 镜像版本 / 等待策略只在这里定义，repo 集成测试与结构/行为对齐检查共用同一份，
// 避免两侧跑在不同 MySQL 版本上得出不同结论。
type MySQL struct {
	// DSN 应用用连接串：parseTime / loc / time_zone 已由 config.NormalizeMySQLDSN 归一。
	DSN string
	// MigrationDSN 打开 multiStatements，供迁移与结构查询直连（与生产 migrate 容器同款）。
	MigrationDSN string
	// AdminDSN 是 root 连接（同样打开 multiStatements），只供测试内重建数据库：
	// 官方镜像只把 test 用户授权在初始库（MYSQL_DATABASE）上，行为回放测试需要
	// CREATE/DROP DATABASE 与回放库内迁移，不能把 test 提成全局管理员。
	AdminDSN  string
	container *tcmysql.MySQLContainer
}

// StartMySQL 启动 MySQL 8.4 并执行 migrations/mysql 迁移链。
func StartMySQL(ctx context.Context) (*MySQL, error) {
	container, err := tcmysql.Run(ctx, "mysql:8.4",
		tcmysql.WithDatabase("app_test"),
		tcmysql.WithUsername("test"),
		tcmysql.WithPassword("test"),
		// 模块默认策略就是 wait.ForLog("port: 3306  MySQL Community Server")，
		// 这里沿用同一标记但把启动窗口放宽到 3 分钟：mysql:8.4 首次初始化
		// 在 CI runner 上可能超过默认 60s。
		testcontainers.WithWaitStrategy(
			wait.ForLog("port: 3306  MySQL Community Server").
				WithStartupTimeout(3*time.Minute),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start mysql: %w", err)
	}

	rawDSN, err := container.ConnectionString(ctx)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("mysql dsn: %w", err)
	}
	dsn, err := config.NormalizeMySQLDSN(rawDSN)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("normalize dsn: %w", err)
	}
	migrationDSN, err := mysqlMigrationDSN(dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("build migration dsn: %w", err)
	}
	adminDSN, err := mysqlAdminDSN(dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("build admin dsn: %w", err)
	}

	migDB, err := sql.Open("mysql", migrationDSN)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("open migration connection: %w", err)
	}
	if err := ApplyMigrations(migDB, "mysql", migrations.FS, "mysql"); err != nil {
		_ = migDB.Close()
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("apply mysql migrations: %w", err)
	}
	_ = migDB.Close()

	return &MySQL{DSN: dsn, MigrationDSN: migrationDSN, AdminDSN: adminDSN, container: container}, nil
}

// MustStartMySQL 同 StartMySQL，失败时终止测试。
func MustStartMySQL(ctx context.Context, t *testing.T) *MySQL {
	t.Helper()
	m, err := StartMySQL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *MySQL) Close(ctx context.Context) {
	if m == nil || m.container == nil {
		return
	}
	_ = m.container.Terminate(ctx)
}

// mysqlMigrationDSN 为迁移连接打开 multiStatements：生产 migrate 容器通过 URL 形式
// 自动设置该选项，而 WithInstance 不会；迁移驱动对每个文件只做一次 Exec。
func mysqlMigrationDSN(normalized string) (string, error) {
	cfg, err := drivermysql.ParseDSN(normalized)
	if err != nil {
		return "", err
	}
	cfg.MultiStatements = true
	return cfg.FormatDSN(), nil
}

// mysqlAdminDSN 把归一化 DSN 切换成 root 连接（同样打开 multiStatements）。
// 模块 v0.42.0 的 WithDefaultCredentials 在最后执行，会把 MYSQL_ROOT_PASSWORD
// 设为 MYSQL_PASSWORD，所以 root 口令与 test 相同，这里只需换用户名。
func mysqlAdminDSN(normalized string) (string, error) {
	cfg, err := drivermysql.ParseDSN(normalized)
	if err != nil {
		return "", err
	}
	cfg.User = "root"
	cfg.MultiStatements = true
	return cfg.FormatDSN(), nil
}

// Redis 封装临时 Redis 容器。
type Redis struct {
	URL       string
	container testcontainers.Container
}

// StartRedis 启动 Redis 7。
func StartRedis(ctx context.Context) (*Redis, error) {
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start redis: %w", err)
	}

	host, err := container.Host(ctx)
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("redis host: %w", err)
	}
	port, err := container.MappedPort(ctx, "6379/tcp")
	if err != nil {
		_ = container.Terminate(ctx)
		return nil, fmt.Errorf("redis port: %w", err)
	}

	return &Redis{
		URL:       fmt.Sprintf("redis://%s:%s/0", host, port.Port()),
		container: container,
	}, nil
}

// MustStartRedis 同 StartRedis，失败时终止测试。
func MustStartRedis(ctx context.Context, t *testing.T) *Redis {
	t.Helper()
	r, err := StartRedis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *Redis) Close(ctx context.Context) {
	if r == nil || r.container == nil {
		return
	}
	_ = r.container.Terminate(ctx)
}
