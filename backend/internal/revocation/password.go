package revocation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"backend/internal/repo"
	baseservice "backend/internal/service"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// PasswordUpdater 是两种改密入口共用的事务及吊销边界。
// bool 仅表示会话已吊销；err=nil 表示密码与补偿任务已提交。
type PasswordUpdater interface {
	UpdatePassword(context.Context, uuid.UUID, string) (bool, error)
}

// PasswordWriter 原子写入密码与任务，再尝试按固定边界立即吊销。
type PasswordWriter struct {
	baseservice.LogSupport
	tx      repo.UserRevocationTxRunner
	pending repo.PendingRevocationRepo
	revoker UserRevoker
}

// NewPasswordWriter 由 app 注入生产事务、任务仓储与吊销器。
func NewPasswordWriter(tx repo.UserRevocationTxRunner, pending repo.PendingRevocationRepo, revoker UserRevoker, logger *zap.Logger) *PasswordWriter {
	w := &PasswordWriter{tx: tx, pending: pending, revoker: revoker}
	w.SetLogger(logger)
	return w
}

func (w *PasswordWriter) UpdatePassword(ctx context.Context, id uuid.UUID, hash string) (bool, error) {
	// 禁止未装配时退回非事务写入，否则密码生效而任务丢失。
	if w.tx == nil || w.pending == nil {
		return false, errors.New("password revocation transaction is not configured")
	}
	var task *repo.PendingRevocation
	err := w.tx.WithUserRevocationTx(ctx, func(users repo.UserRepo, pending repo.PendingRevocationRepo) error {
		if _, err := users.UpdatePassword(ctx, id, hash); err != nil {
			return fmt.Errorf("update password: %w", err)
		}
		var err error
		// 在密码写入取得行锁后取边界；事务重试时重新取得任务快照。
		task, err = pending.Upsert(ctx, id, time.Now())
		return err
	})
	if err != nil {
		return false, err
	}
	if w.revoker == nil || task == nil {
		w.LogInternal(ctx, "password revocation deferred", errors.New("revoker or task missing"), baseservice.UserIDField(id.String()))
		return false, nil
	}
	if err := w.revoker.RevokeUser(ctx, id.String(), task.BoundaryAt); err != nil {
		w.LogInternal(ctx, "password revocation deferred", err, baseservice.UserIDField(id.String()))
		return false, nil
	}
	// 删除失败不改变已吊销的事实，保留任务由补偿器按固定边界幂等重试。
	if err := w.pending.Delete(ctx, id, task.RequestID); err != nil {
		w.LogInternal(ctx, "clear password revocation", err, baseservice.UserIDField(id.String()))
	}
	return true, nil
}
