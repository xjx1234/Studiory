//go:build integration

package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"backend/internal/app"
	"backend/internal/repo"
	"backend/internal/revocation"
	"backend/pkg/errcode"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func TestChangePassword_RevocationRecoversAfterRestart(t *testing.T) {
	ctx := t.Context()
	dsn, closeDB, err := startE2EDatabase(ctx, e2eDBDriver)
	if err != nil {
		t.Fatalf("start isolated database: %v", err)
	}
	t.Cleanup(func() { closeDB(context.Background()) })
	checkPasswordRevocation(t, dsn, true)
}

// restart=true 验证原实例退出后的恢复；false 验证原实例仍在线时由另一实例接管。
func checkPasswordRevocation(t *testing.T, dsn string, restart bool) {
	t.Helper()
	ctx := t.Context()
	cfg := testConfig(e2eDBDriver, dsn, e2eApp.Cfg.RedisURL)
	cfg.RedisKeyPrefix = "restart-" + uuid.NewString()
	before, err := app.New(ctx, cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("start first app: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			before.Close()
		}
	})

	const oldPassword, newPassword = "Str0ng!Pass", "N3w!Password"
	phone := uniquePhone()
	old := registerAndLoginOn(t, before.Router, phone, oldPassword)
	uid, err := uuid.Parse(old.User.ID)
	if err != nil {
		t.Fatalf("parse user ID: %v", err)
	}
	before.Redis.AddHook(revocationWriteFault{
		sessionsKey: cfg.RedisKeyPrefix + ":sessions:uid:" + uid.String(),
		boundaryKey: cfg.RedisKeyPrefix + ":revoke:uid:" + uid.String(),
	})
	change, body := doJSONOn(t, before.Router, http.MethodPatch, "/api/v1/user/password", map[string]string{
		"old_password": oldPassword,
		"new_password": newPassword,
	}, bearer(old.Tokens.AccessToken)...)
	if change.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("change password: http=%d body=%s", change.Code, change.Body.String())
	}
	var result struct {
		SessionsRevoked *bool `json:"sessions_revoked"`
	}
	if err := json.Unmarshal(body.Data, &result); err != nil || result.SessionsRevoked == nil || *result.SessionsRevoked {
		t.Fatalf("change password must report pending revocation: data=%s err=%v", body.Data, err)
	}
	pending := before.Store.PendingRevocations()
	tasks, err := pending.List(ctx, time.Now().Add(time.Hour), 0)
	if err != nil || len(tasks) != 1 || tasks[0].UserID != uid || tasks[0].RequestID == uuid.Nil {
		t.Fatalf("expected one persisted revocation for %v: tasks=%+v err=%v", uid, tasks, err)
	}

	// 两个吊销写入都失败：旧 access 仍能通过，避免因部分吊销或 Redis 读故障误判。
	profile, body := doJSONOn(t, before.Router, http.MethodGet, "/api/v1/user/profile", nil, bearer(old.Tokens.AccessToken)...)
	if profile.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("old access before recovery: http=%d body=%s", profile.Code, profile.Body.String())
	}
	waitPastBoundary(t, tasks[0].BoundaryAt)
	fresh := loginOn(t, before.Router, phone, newPassword)
	if restart {
		before.Close()
		closed = true
	}

	// 相同 DB/Redis 命名空间、全新连接和后台循环。故障仅挂在旧客户端，
	// 因此新实例不需要改表、删键或手动调用补偿器来恢复。
	after, err := app.New(ctx, cfg, zap.NewNop())
	if err != nil {
		t.Fatalf("start second app: %v", err)
	}
	t.Cleanup(after.Close)
	waitForStartupRevocation(t, after.Store.PendingRevocations())
	if !restart {
		// 先确认旧实例也立即看到了另一副本写入的吊销边界，再让它下线。
		w, response := doJSONOn(t, before.Router, http.MethodGet, "/api/v1/user/profile", nil, bearer(old.Tokens.AccessToken)...)
		if w.Code != http.StatusUnauthorized || response.Code != errcode.ErrInvalidToken.Code {
			t.Fatalf("original replica still accepts revoked access: HTTP %d/%d", w.Code, response.Code)
		}
		before.Close()
		closed = true
	}

	for _, check := range []struct {
		name string
		pair tokenPair
		want int
		code int
	}{
		{"old", old.Tokens, http.StatusUnauthorized, errcode.ErrInvalidToken.Code},
		{"new", fresh.Tokens, http.StatusOK, 0},
	} {
		w, body := doJSONOn(t, after.Router, http.MethodGet, "/api/v1/user/profile", nil, bearer(check.pair.AccessToken)...)
		if w.Code != check.want || body.Code != check.code {
			t.Errorf("%s access after recovery: http=%d want=%d body=%s", check.name, w.Code, check.want, w.Body.String())
		}
		w, body = doJSONOn(t, after.Router, http.MethodPost, "/api/v1/auth/refresh", map[string]string{
			"refresh_token": check.pair.RefreshToken,
		})
		if w.Code != check.want || body.Code != check.code {
			t.Errorf("%s refresh after recovery: http=%d want=%d body=%s", check.name, w.Code, check.want, w.Body.String())
		}
	}
}

func waitPastBoundary(t *testing.T, boundary time.Time) {
	t.Helper()
	// 等到边界所在毫秒结束后再登录，不让测试结果依赖请求恰好跨过毫秒边界。
	delay := time.Until(time.UnixMilli(boundary.UnixMilli() + 1))
	if delay > time.Second {
		t.Fatalf("persisted boundary %v is unexpectedly in the future (%v)", boundary, delay)
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

func waitForStartupRevocation(t *testing.T, pending repo.PendingRevocationRepo) {
	t.Helper()
	// 小于默认补偿周期（30s），即使周期扫描存在，也不能替代启动扫描让测试通过。
	ctx, cancel := context.WithTimeout(t.Context(), revocation.DefaultInterval/3)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		// 也要查暂未到期的任务：否则退避会让行从当前批次消失，造成误通过。
		rows, err := pending.List(ctx, time.Now().Add(time.Hour), 0)
		if err != nil {
			t.Fatalf("read pending revocations after restart: %v", err)
		}
		if len(rows) == 0 {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("startup worker did not clear the pending task: request_id=%v attempts=%d next_attempt_at=%v last_error=%q",
				rows[0].RequestID, rows[0].Attempts, rows[0].NextAttemptAt, rows[0].LastError)
		}
	}
}

// revocationWriteFault 仅阻断目标用户的单键吊销脚本。会话注册脚本有两个 key；
// 鉴权读、登录、限流等操作仍访问 Redis，不启用 fail-open，也不会清空会话数据。
type revocationWriteFault struct {
	sessionsKey string
	boundaryKey string
}

func (f revocationWriteFault) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if cmd.Name() == "eval" && len(args) >= 4 && args[2] == 1 && (args[3] == f.sessionsKey || args[3] == f.boundaryKey) {
			return errors.New("test fault: revocation write unavailable")
		}
		return next(ctx, cmd)
	}
}

func (revocationWriteFault) DialHook(next redis.DialHook) redis.DialHook { return next }

func (revocationWriteFault) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
