package revocation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"backend/internal/repo"

	"go.uber.org/zap"
)

const (
	// DefaultInterval 是补偿器的默认重试间隔。Redis 故障期间待补偿行按「用户」
	// 合并（同一用户只保留最新一条），量级很小，30s 足够让恢复后的权限回收迅速收敛。
	DefaultInterval = 30 * time.Second
	// DefaultBatch 是单轮最多处理的行数：故障积压时也要让单轮有界，避免与请求争抢连接。
	DefaultBatch = 100

	// RetryDelay 是失败任务的基础退避；实际延迟 = RetryDelay * attempts（封顶 MaxRetryDelay）。
	// 没有退避时，最早的一批持续失败任务会一直排在批次前面，把名额占满，
	// 后面的健康任务永远等不到处理（批次与列表顺序都不保证公平）。
	RetryDelay = 30 * time.Second
	// MaxRetryDelay 是退避上限：Redis 长时间不可用时也要保证恢复后能较快收敛。
	MaxRetryDelay = 10 * time.Minute

	// DefaultRoundTimeout 是单轮补偿的总预算（含列表查询与逐条吊销）。
	// 没有它时一轮会跟随 background ctx 无限期挂着：Redis 半死不活时
	// 单轮可能拖到进程退出，与关库/关 Redis 并发。
	DefaultRoundTimeout = 30 * time.Second
)

// retryDelay 计算失败任务的下次执行延迟（线性退避，封顶）。
func retryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := RetryDelay * time.Duration(attempts)
	if delay > MaxRetryDelay {
		return MaxRetryDelay
	}
	return delay
}

// UserRevoker 按固定边界吊销用户的会话与 access token（由 Revoker 实现）。
type UserRevoker interface {
	RevokeUser(ctx context.Context, userID string, boundary time.Time) error
}

// Observer 区分本实例本轮取到的行数和所有实例共享的数据库积压快照。
type Observer interface {
	ObserveRevocationBatchSize(size int)
	ObserveRevocationBacklog(total, due int64, sampledAt time.Time)
	ObserveRevocationReconcile(result string)
}

// Compensator 按 outbox 表重试未完成的会话吊销。
//
// 设计取舍：
//   - 每轮只取「到期任务」（next_attempt_at <= now），失败后按 attempts 退避，
//     保证持续失败的任务不会长期占满批次；
//   - 单条失败只记账不中断，保证一轮内其他用户能被处理；
//   - 单轮失败不返回致命错误：补偿器是后台兜底，不能因为 Redis 长时间不可用而退出；
//   - 多副本部署时每个副本都会跑：吊销带固定边界且幂等，重复执行不会误伤新会话。
type Compensator struct {
	pending      repo.PendingRevocationRepo
	revoker      UserRevoker
	interval     time.Duration
	batch        int
	roundTimeout time.Duration
	observer     Observer
	logger       *zap.Logger
	now          func() time.Time

	// done 在 Run 退出后关闭，供 App.Close 等待在途补偿结束再关 DB/Redis。
	done chan struct{}
}

// Option 配置补偿器。
type Option func(*Compensator)

// WithLogger 注入日志；未注入时不输出。
func WithLogger(logger *zap.Logger) Option {
	return func(c *Compensator) {
		c.logger = logger
	}
}

// WithInterval 覆盖默认重试间隔（测试用）。
func WithInterval(d time.Duration) Option {
	return func(c *Compensator) {
		if d > 0 {
			c.interval = d
		}
	}
}

// WithBatch 覆盖单轮处理上限。
func WithBatch(n int) Option {
	return func(c *Compensator) {
		if n > 0 {
			c.batch = n
		}
	}
}

// WithRoundTimeout 覆盖单轮补偿的总预算（测试用）。
func WithRoundTimeout(d time.Duration) Option {
	return func(c *Compensator) {
		if d > 0 {
			c.roundTimeout = d
		}
	}
}

// WithObserver 注入积压/重试结果观察者（指标）；未注入时不输出。
func WithObserver(o Observer) Option {
	return func(c *Compensator) {
		c.observer = o
	}
}

// NewCompensator 创建补偿器。
func NewCompensator(pending repo.PendingRevocationRepo, revoker UserRevoker, opts ...Option) *Compensator {
	c := &Compensator{
		pending:      pending,
		revoker:      revoker,
		interval:     DefaultInterval,
		batch:        DefaultBatch,
		roundTimeout: DefaultRoundTimeout,
		now:          time.Now,
		done:         make(chan struct{}),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Done 返回一个在 Run 退出后关闭的 channel：调用方（App.Close）必须等它关闭，
// 再关闭补偿器持有的 DB / Redis，否则在途的 ReconcileOnce 会撞上 "is closed"。
func (c *Compensator) Done() <-chan struct{} {
	return c.done
}

// Stats 是一轮补偿的结果，供测试与日志使用。
type Stats struct {
	// Pending 是本轮读到的批次大小，受 batch 限制，不是全表积压。
	Pending int
	// Revoked 是吊销并成功清除 outbox 行的数量。
	Revoked int
	// Failed 是吊销、记账或清除失败的数量（下一轮会按退避重试）。
	Failed int
	// Err 在读列表阶段失败时非空（此时无法得知积压情况）。
	Err error
}

// Run 启动补偿循环：先立即补偿一次（进程重启前积压的任务不必再等一个 interval），
// 之后按 interval 周期执行，直到 ctx 取消；退出时关闭 Done()。
func (c *Compensator) Run(ctx context.Context) {
	defer close(c.done)

	c.reconcile(ctx)

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.reconcile(ctx)
		}
	}
}

// reconcile 执行一轮，并给整轮套上独立超时：单条任务卡住不能拖住后续轮次，
// 也不能让停机等待无限延长。父 ctx 取消时子 ctx 立即结束，ReconcileOnce
// 在逐条循环里会观察到并尽快返回。
func (c *Compensator) reconcile(ctx context.Context) {
	roundCtx, cancel := context.WithTimeout(ctx, c.roundTimeout)
	defer cancel()

	stats := c.ReconcileOnce(roundCtx)
	switch {
	case stats.Err != nil && (errors.Is(stats.Err, context.Canceled) || errors.Is(stats.Err, context.DeadlineExceeded)):
		// 停机取消或单轮超时：不是补偿失败，降级为 debug，避免停机时刷 warn 误导排障。
		c.debug("session revocation compensator: round interrupted",
			zap.Error(stats.Err),
			zap.Int("batch_size", stats.Pending),
			zap.Int("revoked", stats.Revoked),
		)
	case stats.Err != nil:
		c.warn("session revocation compensator: list pending failed", zap.Error(stats.Err))
	case stats.Failed > 0:
		c.warn("session revocation compensator: some revocations still pending",
			zap.Int("batch_size", stats.Pending),
			zap.Int("revoked", stats.Revoked),
			zap.Int("failed", stats.Failed),
		)
	case stats.Revoked > 0:
		c.info("session revocation compensator: pending revocations completed",
			zap.Int("revoked", stats.Revoked),
		)
	}
}

// ReconcileOnce 执行一轮补偿：读出到期任务，逐条按任务自带的边界吊销并清除。
func (c *Compensator) ReconcileOnce(ctx context.Context) Stats {
	var stats Stats
	now := c.now()

	rows, err := c.pending.List(ctx, now, c.batch)
	if err != nil {
		stats.Err = err
		return stats
	}
	stats.Pending = len(rows)
	c.observeBacklog(ctx, now, len(rows))

	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			stats.Err = err
			return stats
		}

		// 边界来自任务本身，不取执行时刻：重试与多副本重复执行都只影响边界之前的凭证。
		if err := c.revoker.RevokeUser(ctx, row.UserID.String(), row.BoundaryAt); err != nil {
			stats.Failed++
			c.observeReconcile(resultFailed)
			c.warn("session revocation retry failed",
				zap.String("user_id", row.UserID.String()),
				zap.Int64("version", row.Version),
				zap.String("boundary", row.BoundaryAt.UTC().Format(time.RFC3339Nano)),
				zap.Int("attempts", row.Attempts+1),
				zap.Error(err),
			)
			c.recordFailure(ctx, row, err)
			continue
		}

		// 删除带任务身份（request_id）：若期间用户又发生了新的权限变更，这条旧结果不能删掉新请求。
		if err := c.pending.Delete(ctx, row.UserID, row.RequestID); err != nil {
			// 吊销本身已成功，只是 outbox 行没删掉：必须同样退避，
			// 否则这一行永远排在批次最前面，把后面的健康任务饿死（下一轮会用同一边界
			// 幂等地重试，不会误伤新登录）。
			stats.Failed++
			c.observeReconcile(resultClearFailed)
			c.warn("clear pending revocation failed",
				zap.String("user_id", row.UserID.String()),
				zap.Int64("version", row.Version),
				zap.Error(err),
			)
			c.recordFailure(ctx, row, fmt.Errorf("clear pending revocation: %w", err))
			continue
		}
		stats.Revoked++
		c.observeReconcile(resultRevoked)
	}
	return stats
}

// 单条任务的处置结果，用于 session_revocation_reconcile_total{result}。
const (
	resultRevoked     = "revoked"
	resultFailed      = "failed"
	resultClearFailed = "clear_failed"
)

// 仅在启用指标时、处理本轮任务前做一次聚合。统计失败保留旧快照，不中止吊销。
func (c *Compensator) observeBacklog(ctx context.Context, now time.Time, batchSize int) {
	if c.observer == nil {
		return
	}
	c.observer.ObserveRevocationBatchSize(batchSize)
	countCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	total, due, err := c.pending.Counts(countCtx, now)
	if err != nil {
		if ctx.Err() == nil {
			c.warn("session revocation compensator: backlog snapshot failed", zap.Error(err))
		}
		return
	}
	c.observer.ObserveRevocationBacklog(total, due, now)
}

func (c *Compensator) observeReconcile(result string) {
	if c.observer != nil {
		c.observer.ObserveRevocationReconcile(result)
	}
}

// recordFailure 统一处理「本轮没做完」的任务：记账 + 退避。
//
// 吊销失败与删除失败走同一条路径。任何失败都必须推进 next_attempt_at，
// 否则该任务会一直满足「到期」条件、长期占用批次名额，让后续健康任务排不上。
func (c *Compensator) recordFailure(ctx context.Context, row *repo.PendingRevocation, cause error) {
	now := c.now()
	next := now.Add(retryDelay(row.Attempts + 1))
	if err := c.pending.RecordAttempt(ctx, row.UserID, row.RequestID, cause.Error(), now, next); err != nil {
		// 记账失败不影响下一轮重试（行还在），只多一条日志。
		c.warn("record revocation attempt failed",
			zap.String("user_id", row.UserID.String()),
			zap.Error(err),
		)
	}
}

func (c *Compensator) warn(msg string, fields ...zap.Field) {
	if c.logger != nil {
		c.logger.Warn(msg, fields...)
	}
}

func (c *Compensator) info(msg string, fields ...zap.Field) {
	if c.logger != nil {
		c.logger.Info(msg, fields...)
	}
}

func (c *Compensator) debug(msg string, fields ...zap.Field) {
	if c.logger != nil {
		c.logger.Debug(msg, fields...)
	}
}
