package store

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
)

type MySQLOptions struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxIdleTime time.Duration
	ConnMaxLifetime time.Duration

	// StatementTimeout 通过 DSN 参数下发到每个新建连接：max_execution_time
	// 约束只读 SELECT（含 FOR UPDATE 等锁定读的锁等待），innodb_lock_wait_timeout
	// 兜底 DML 的锁等待。详见 applyMySQLStatementTimeout（0 = 不设置）。
	StatementTimeout time.Duration
}

func NewMySQL(ctx context.Context, dsn string, opts MySQLOptions, log *zap.Logger) (*sql.DB, error) {
	cfg, err := drivermysql.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	applyMySQLStatementTimeout(cfg, opts.StatementTimeout)

	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	if opts.MaxOpenConns > 0 {
		db.SetMaxOpenConns(opts.MaxOpenConns)
	}
	if opts.MaxIdleConns > 0 {
		db.SetMaxIdleConns(opts.MaxIdleConns)
	}
	if opts.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(opts.ConnMaxIdleTime)
	}
	if opts.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(opts.ConnMaxLifetime)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if log != nil {
		log.Info("MySQL 连接成功",
			zap.Int("max_open_conns", opts.MaxOpenConns),
			zap.Int("max_idle_conns", opts.MaxIdleConns),
			zap.Duration("statement_timeout", opts.StatementTimeout),
		)
	}
	return db, nil
}

// applyMySQLStatementTimeout 通过 DSN 参数（go-sql-driver 对未知参数逐连接执行
// SET <param> = <value>）把语句预算下发到每个新建连接：
//
//   - max_execution_time（毫秒）：只读 SELECT 的服务端执行上限，超时报 3024。
//     实测 8.4 锁定读（SELECT ... FOR UPDATE）的锁等待同样受其约束；DML 不受约束。
//     SLEEP()/BENCHMARK() 会吸收中断（返回 1/0 而非报错），不能作为探针。
//   - innodb_lock_wait_timeout（秒，向上取整、至少 1）：DML 锁等待的服务端兜底，
//     超时报 1205。与 max_execution_time 同预算，使 MySQL 的锁等待边界与 PG
//     statement_timeout 语义对齐。
//
// 请求级 ctx 取消只会让驱动关闭客户端连接，服务端不会随断连中止执行：阻塞语句
// 持续到锁等待结束（最坏 innodb_lock_wait_timeout），且已执行的 DML 可能照常提交。
// 这两个参数只约束服务端执行时长，不改变该语义。
//
// 0 表示不设置（沿用库默认：max_execution_time=0 不限、锁等待 50s）。
func applyMySQLStatementTimeout(cfg *drivermysql.Config, timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string, 2)
	}
	ms := timeout.Milliseconds()
	if ms < 1 {
		ms = 1 // 正超时必须有上限，避免亚毫秒值被截断成 0（=不限制）
	}
	cfg.Params["max_execution_time"] = strconv.FormatInt(ms, 10)
	lockWaitSeconds := int64(math.Ceil(timeout.Seconds()))
	if lockWaitSeconds < 1 {
		lockWaitSeconds = 1
	}
	cfg.Params["innodb_lock_wait_timeout"] = strconv.FormatInt(lockWaitSeconds, 10)
}
