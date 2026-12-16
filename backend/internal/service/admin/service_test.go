package adminservice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/revocation"
	"backend/internal/service/domainerr"
	"backend/internal/session"
	"backend/internal/testutil"
	"backend/pkg/pagination"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func strPtr(s string) *string { return &s }

// fakeAuditObserver 记录审计失败指标的上报原因。
type fakeAuditObserver struct {
	reasons []string
}

func (f *fakeAuditObserver) ObserveAuditWriteFailed(reason string) {
	f.reasons = append(f.reasons, reason)
}

func seedUser(r *testutil.FakeUserRepo, role, status string, phone string, created time.Time) *repo.User {
	id := uuid.New()
	u := &repo.User{
		ID:        id,
		Phone:     strPtr(phone),
		Nickname:  "u-" + phone,
		Role:      role,
		Status:    status,
		CreatedAt: created,
		UpdatedAt: created,
	}
	r.Users[id] = u
	return u
}

func newRDB(t *testing.T) (*miniredis.Miniredis, redis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	return mr, redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

// newTestRevoker 装配真实吊销组件（miniredis + 会话存储），覆盖 outbox 与吊销链路。
func newTestRevoker(t *testing.T) (*miniredis.Miniredis, *session.Store, *revocation.Revoker) {
	t.Helper()
	mr, rdb := newRDB(t)
	sessions := session.NewStore(rdb, "test", true, time.Hour, true)
	return mr, sessions, revocation.NewRevoker(sessions, rdb, "test", time.Hour)
}

func page(p, size int) pagination.Query { return pagination.Query{Page: p, PageSize: size} }

// newSvc 装配带同事务执行器的服务；runner 复用内存用户仓库并模拟回滚，
// pending 同时作为事务内的登记入口与提交后的清理入口（与生产同一个仓储一致）。
func newSvc(r *testutil.FakeUserRepo, opts ...Option) (Service, *testutil.FakeUserAuditTx, *testutil.FakeAuditRepo) {
	audit := &testutil.FakeAuditRepo{}
	pending := testutil.NewFakePendingRevocationRepo()
	runner := &testutil.FakeUserAuditTx{Users: r, Audit: audit, Pending: pending}
	base := []Option{WithUserAuditTxRunner(runner), WithPendingRevocations(pending)}
	svc := New(r, append(base, opts...)...)
	return svc, runner, audit
}

// pendingOf 取出 runner 持有的内存 outbox，供 outbox 相关用例断言。
func pendingOf(t *testing.T, runner *testutil.FakeUserAuditTx) *testutil.FakePendingRevocationRepo {
	t.Helper()
	pending, ok := runner.Pending.(*testutil.FakePendingRevocationRepo)
	if !ok {
		t.Fatalf("runner.Pending = %T, want *testutil.FakePendingRevocationRepo", runner.Pending)
	}
	return pending
}

// retryAuditRunner 模拟 MySQL 方言对 1213 死锁的整事务重试：闭包失败后从头再执行一次。
type retryAuditRunner struct {
	inner    *testutil.FakeUserAuditTx
	attempts int
}

func (r *retryAuditRunner) WithUserAuditTx(ctx context.Context, fn func(repo.UserRepo, repo.AdminAuditRepo, repo.PendingRevocationRepo) error) error {
	r.attempts++
	if err := r.inner.WithUserAuditTx(ctx, fn); err != nil {
		r.attempts++
		return r.inner.WithUserAuditTx(ctx, fn)
	}
	return nil
}

func TestListUsers_PaginationAndOrder(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	base := time.Now()
	seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", base.Add(1*time.Second))
	seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", base.Add(2*time.Second))
	seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000003", base.Add(3*time.Second))

	svc := New(r)

	list, e := svc.ListUsers(context.Background(), ListInput{}, page(1, 2))
	if e != nil {
		t.Fatalf("list failed: %+v", e)
	}
	if list.Total != 3 {
		t.Fatalf("total = %d, want 3", list.Total)
	}
	if len(list.Items) != 2 {
		t.Fatalf("items = %d, want 2 (page size)", len(list.Items))
	}
	// 创建时间倒序：最新的 13800000003 在最前
	if list.Items[0].Phone != "13800000003" {
		t.Fatalf("first item phone = %s, want newest 13800000003", list.Items[0].Phone)
	}
}

func TestListUsers_StatusFilter(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	now := time.Now()
	seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", now)
	seedUser(r, repo.RoleUser, repo.StatusDisabled, "13800000002", now)

	svc := New(r)

	list, e := svc.ListUsers(context.Background(), ListInput{Status: repo.StatusDisabled}, page(1, 20))
	if e != nil {
		t.Fatalf("list failed: %+v", e)
	}
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].Status != repo.StatusDisabled {
		t.Fatalf("unexpected filtered result: %+v", list)
	}
}

func TestListUsers_InvalidStatus(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())
	_, e := svc.ListUsers(context.Background(), ListInput{Status: "bogus"}, page(1, 20))
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestGetUser_NotFound(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())
	_, e := svc.GetUser(context.Background(), uuid.New().String())
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
}

func TestUpdateRole_Success(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())
	_, _, revoker := newTestRevoker(t)
	svc, runner, _ := newSvc(r, WithSessionRevoker(revoker))
	pendingRepo := pendingOf(t, runner)

	item, e := svc.UpdateRole(context.Background(), uuid.New().String(), target.ID.String(), repo.RoleAdmin)
	if e != nil {
		t.Fatalf("update role failed: %+v", e)
	}
	if item.Role != repo.RoleAdmin {
		t.Fatalf("role = %s, want admin", item.Role)
	}
	if item.SessionsRevoked == nil || !*item.SessionsRevoked {
		t.Fatalf("role change should report sessions_revoked=true, got %v", item.SessionsRevoked)
	}
	if runner.Calls != 1 {
		t.Fatalf("tx calls = %d, want 1", runner.Calls)
	}
	// 吊销成功即清掉 outbox 行：接口返回 true 时库里不该留待补偿任务。
	if pendingRepo.Deletes != 1 {
		t.Fatalf("pending deletes = %d, want 1", pendingRepo.Deletes)
	}
	if len(pendingRepo.Rows) != 0 {
		t.Fatalf("pending rows = %d, want 0 after successful revocation", len(pendingRepo.Rows))
	}
}

func TestUpdateRole_InvalidRole(t *testing.T) {
	svc := New(testutil.NewFakeUserRepo())
	_, e := svc.UpdateRole(context.Background(), uuid.New().String(), uuid.New().String(), "superuser")
	if !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("expected invalid_argument, got %+v", e)
	}
}

func TestUpdateRole_CannotModifySelf(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	self := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	svc := New(r)

	_, e := svc.UpdateRole(context.Background(), self.ID.String(), self.ID.String(), repo.RoleUser)
	if !domainerr.IsCode(e, domainerr.CodeCannotModifySelf) {
		t.Fatalf("expected cannot_modify_self, got %+v", e)
	}
}

// TestUpdateRole_NoRunnerFailsLoud 未装配同事务执行器时必须响亮失败：
// 管理写操作不能在没有审计通道时静默生效。
func TestUpdateRole_NoRunnerFailsLoud(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())
	svc := New(r)

	_, e := svc.UpdateRole(context.Background(), uuid.New().String(), target.ID.String(), repo.RoleAdmin)
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
	if target.Role != repo.RoleUser {
		t.Fatal("role changed despite missing tx runner")
	}
}

func TestSetStatus_DisableRevokesTokens(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())

	mr, _, revoker := newTestRevoker(t)
	svc, _, _ := newSvc(r, WithSessionRevoker(revoker))

	item, e := svc.SetStatus(context.Background(), uuid.New().String(), target.ID.String(), repo.StatusDisabled)
	if e != nil {
		t.Fatalf("set status failed: %+v", e)
	}
	if item.Status != repo.StatusDisabled {
		t.Fatalf("status = %s, want disabled", item.Status)
	}

	revokeKey := "test:revoke:uid:" + target.ID.String()
	if !mr.Exists(revokeKey) {
		t.Fatalf("expected revoke key %s to be set after disabling", revokeKey)
	}
	if item.SessionsRevoked == nil || !*item.SessionsRevoked {
		t.Fatalf("disable should report sessions_revoked=true, got %v", item.SessionsRevoked)
	}
}

// TestSetStatus_ReportsRevocationFailure 吊销写失败时变更已提交，接口仍返回成功，
// 但必须把 sessions_revoked=false 告诉调用方；outbox 行保留，等待补偿器重试。
func TestSetStatus_ReportsRevocationFailure(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())

	mr, _, revoker := newTestRevoker(t)
	mr.Close() // 让后续 Redis 写入失败
	svc, runner, _ := newSvc(r, WithSessionRevoker(revoker))
	pendingRepo := pendingOf(t, runner)

	item, e := svc.SetStatus(context.Background(), uuid.New().String(), target.ID.String(), repo.StatusDisabled)
	if e != nil {
		t.Fatalf("disable should succeed even when revocation fails: %+v", e)
	}
	if item.Status != repo.StatusDisabled {
		t.Fatalf("status = %s, want disabled", item.Status)
	}
	if item.SessionsRevoked == nil || *item.SessionsRevoked {
		t.Fatalf("expected sessions_revoked=false, got %v", item.SessionsRevoked)
	}
	// 吊销失败时 outbox 行必须还在：进程重启后靠它继续补偿。
	if _, ok := pendingRepo.Rows[target.ID]; !ok {
		t.Fatal("pending revocation row was cleared despite failed revocation")
	}
	if pendingRepo.Deletes != 0 {
		t.Fatalf("pending deletes = %d, want 0 when revocation failed", pendingRepo.Deletes)
	}
}

// TestSetStatus_NonCanonicalUserIDStillRevokes 验证管理员用非 canonical 形式（大写）的 id
// 禁用用户时，吊销键依然写在 canonical UUID 上——中间件读的是 JWT 里的 canonical uid，
// 写错形式等于「200 OK 但一个 token 都没吊销」。
func TestSetStatus_NonCanonicalUserIDStillRevokes(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())

	mr, sessions, revoker := newTestRevoker(t)
	svc, _, _ := newSvc(r, WithSessionRevoker(revoker))

	ctx := context.Background()
	sid := session.NewSessionID()
	if err := sessions.Register(ctx, target.ID.String(), sid); err != nil {
		t.Fatalf("register session: %v", err)
	}

	canonical := target.ID.String()
	upper := strings.ToUpper(canonical)
	if upper == canonical {
		t.Fatal("test precondition broken: uppercase form equals canonical")
	}

	if _, e := svc.SetStatus(ctx, uuid.New().String(), upper, repo.StatusDisabled); e != nil {
		t.Fatalf("set status with uppercase id failed: %+v", e)
	}

	if !mr.Exists("test:revoke:uid:" + canonical) {
		t.Errorf("expected canonical revoke key test:revoke:uid:%s to be set", canonical)
	}
	if mr.Exists("test:revoke:uid:" + upper) {
		t.Error("revoke key written under the non-canonical form — nobody reads it back")
	}
	if sessions.Validate(ctx, canonical, sid) {
		t.Error("session registered under canonical id survived RevokeAll(non-canonical id)")
	}

	// 改角色同样要吊销（旧 token 携带旧 role）。
	other := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())
	mr.FlushAll()
	sid2 := session.NewSessionID()
	if err := sessions.Register(ctx, other.ID.String(), sid2); err != nil {
		t.Fatalf("register session: %v", err)
	}
	if _, e := svc.UpdateRole(ctx, uuid.New().String(), "{"+other.ID.String()+"}", repo.RoleAdmin); e != nil {
		t.Fatalf("update role with braced id failed: %+v", e)
	}
	if !mr.Exists("test:revoke:uid:" + other.ID.String()) {
		t.Errorf("role change did not revoke canonical key for %s", other.ID.String())
	}
	if sessions.Validate(ctx, other.ID.String(), sid2) {
		t.Error("role change left the old session alive")
	}
}

func TestSetStatus_CannotDisableSelf(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	self := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	svc := New(r)

	_, e := svc.SetStatus(context.Background(), self.ID.String(), self.ID.String(), repo.StatusDisabled)
	if !domainerr.IsCode(e, domainerr.CodeCannotModifySelf) {
		t.Fatalf("expected cannot_modify_self, got %+v", e)
	}
}

func TestSetStatus_SelfReactivateAllowed(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	self := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	svc, runner, _ := newSvc(r)

	// 允许对自己设置 active（仅禁用自己被拦截）
	if _, e := svc.SetStatus(context.Background(), self.ID.String(), self.ID.String(), repo.StatusActive); e != nil {
		t.Fatalf("self re-activate should be allowed, got %+v", e)
	}
	// 恢复 active 不需要吊销，也不该留下待补偿行（否则补偿器会白跑一轮）。
	if rows := pendingOf(t, runner).Rows; len(rows) != 0 {
		t.Fatalf("reactivation registered %d pending revocations, want 0", len(rows))
	}
}

// TestUpdateRole_RejectsDemotingLastAdmin 降权最后一个 active admin 必须被拒绝，
// 且业务拒绝不属于审计失败，不得上报 create_failed。
func TestUpdateRole_RejectsDemotingLastAdmin(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	admin := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	obs := &fakeAuditObserver{}
	svc, runner, _ := newSvc(r, WithAuditObserver(obs))

	_, e := svc.UpdateRole(context.Background(), uuid.New().String(), admin.ID.String(), repo.RoleUser)
	if !domainerr.IsCode(e, domainerr.CodeLastAdmin) {
		t.Fatalf("expected last_admin, got %+v", e)
	}
	if admin.Role != repo.RoleAdmin {
		t.Fatal("role was changed despite the guard")
	}
	if runner.Calls != 1 {
		t.Fatalf("tx calls = %d, want 1 (guard runs inside tx)", runner.Calls)
	}
	if len(obs.reasons) != 0 {
		t.Fatalf("business rejection must not report audit failure, got %v", obs.reasons)
	}
}

// TestUpdateRole_AllowsDemotingWhenAnotherAdminExists 仍有其他可用管理员时允许降权。
func TestUpdateRole_AllowsDemotingWhenAnotherAdminExists(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000002", time.Now())
	svc, _, _ := newSvc(r)

	item, e := svc.UpdateRole(context.Background(), operator.ID.String(), target.ID.String(), repo.RoleUser)
	if e != nil {
		t.Fatalf("demote should be allowed when another admin remains: %+v", e)
	}
	if item.Role != repo.RoleUser {
		t.Fatalf("role = %s, want user", item.Role)
	}
}

// TestSetStatus_RejectsDisablingLastAdmin 禁用最后一个 active admin 必须被拒绝。
func TestSetStatus_RejectsDisablingLastAdmin(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	admin := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	svc, _, _ := newSvc(r)

	_, e := svc.SetStatus(context.Background(), uuid.New().String(), admin.ID.String(), repo.StatusDisabled)
	if !domainerr.IsCode(e, domainerr.CodeLastAdmin) {
		t.Fatalf("expected last_admin, got %+v", e)
	}
	if admin.Status != repo.StatusActive {
		t.Fatal("status was changed despite the guard")
	}
}

// TestUpdateRole_WritesAuditLog 审计必须记录操作者、目标、动作与事务内前后镜像。
func TestUpdateRole_WritesAuditLog(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())
	svc, _, audit := newSvc(r)

	if _, e := svc.UpdateRole(context.Background(), operator.ID.String(), target.ID.String(), repo.RoleAdmin); e != nil {
		t.Fatalf("update role failed: %+v", e)
	}
	if len(audit.Logs) != 1 {
		t.Fatalf("audit logs = %d, want 1", len(audit.Logs))
	}
	entry := audit.Logs[0]
	if entry.Action != AuditActionUpdateRole {
		t.Errorf("action = %q, want %q", entry.Action, AuditActionUpdateRole)
	}
	if entry.OperatorID == nil || *entry.OperatorID != operator.ID {
		t.Errorf("operator = %v, want %s", entry.OperatorID, operator.ID)
	}
	if entry.TargetID == nil || *entry.TargetID != target.ID {
		t.Errorf("target = %v, want %s", entry.TargetID, target.ID)
	}
	if entry.Before["role"] != repo.RoleUser || entry.After["role"] != repo.RoleAdmin {
		t.Errorf("before/after = %v/%v, want role user->admin", entry.Before, entry.After)
	}
}

// TestSetStatus_WritesAuditLog 禁用操作同样留痕，before/after 记录状态变化。
func TestSetStatus_WritesAuditLog(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())
	svc, _, audit := newSvc(r)

	if _, e := svc.SetStatus(context.Background(), operator.ID.String(), target.ID.String(), repo.StatusDisabled); e != nil {
		t.Fatalf("set status failed: %+v", e)
	}
	if len(audit.Logs) != 1 {
		t.Fatalf("audit logs = %d, want 1", len(audit.Logs))
	}
	entry := audit.Logs[0]
	if entry.Action != AuditActionSetStatus {
		t.Errorf("action = %q, want %q", entry.Action, AuditActionSetStatus)
	}
	if entry.Before["status"] != repo.StatusActive || entry.After["status"] != repo.StatusDisabled {
		t.Errorf("before/after = %v/%v, want status active->disabled", entry.Before, entry.After)
	}
}

// TestSetStatus_AuditFailureRollsBack 审计写失败必须回滚业务变更（fail-closed）：
// 接口返回 500、变更不生效、吊销不执行、create_failed 指标恰好上报一次。
func TestSetStatus_AuditFailureRollsBack(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())

	mr, _, revoker := newTestRevoker(t)
	obs := &fakeAuditObserver{}
	svc, runner, audit := newSvc(r,
		WithSessionRevoker(revoker),
		WithAuditObserver(obs),
	)
	audit.Err = errors.New("audit db is down")

	_, e := svc.SetStatus(context.Background(), operator.ID.String(), target.ID.String(), repo.StatusDisabled)
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal (fail-closed), got %+v", e)
	}
	if got := r.Users[target.ID].Status; got != repo.StatusActive {
		t.Fatalf("status after rollback = %q, want active", got)
	}
	if runner.Calls != 1 {
		t.Fatalf("tx calls = %d, want 1", runner.Calls)
	}
	if len(obs.reasons) != 1 || obs.reasons[0] != auditFailCreate {
		t.Fatalf("observed reasons = %v, want [%s]", obs.reasons, auditFailCreate)
	}
	if mr.Exists("test:revoke:uid:" + target.ID.String()) {
		t.Error("revocation must not run for a rolled-back change")
	}
}

// TestSetStatus_AuditFailureAfterRetrySucceeds 模拟 MySQL 方言对 1213 的整事务重试：
// 第一次审计失败触发重试、第二次成功，则操作成功且不得上报 create_failed
// （指标在事务执行器外判定，重试成功即无失败）。
func TestSetStatus_AuditFailureAfterRetrySucceeds(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())

	obs := &fakeAuditObserver{}
	audit := &testutil.FakeAuditRepo{TransientErr: errors.New("deadlock 1213"), Failures: 1}
	inner := &testutil.FakeUserAuditTx{Users: r, Audit: audit}
	runner := &retryAuditRunner{inner: inner}
	svc := New(r, WithUserAuditTxRunner(runner), WithAuditObserver(obs))

	item, e := svc.SetStatus(context.Background(), operator.ID.String(), target.ID.String(), repo.StatusDisabled)
	if e != nil {
		t.Fatalf("retry-success should not fail: %+v", e)
	}
	if item.Status != repo.StatusDisabled {
		t.Fatalf("status = %q, want disabled", item.Status)
	}
	if runner.attempts != 2 {
		t.Fatalf("attempts = %d, want 2", runner.attempts)
	}
	if len(obs.reasons) != 0 {
		t.Fatalf("successful retry must not report audit failure, got %v", obs.reasons)
	}
	if len(audit.Logs) != 1 {
		t.Fatalf("audit logs = %d, want exactly 1 (retry must not duplicate rows)", len(audit.Logs))
	}
}

// TestUpdateRole_InvalidActorRejectedBeforeTx 操作者 ID 无法解析时必须在开启事务前拒绝：
// 不写 NULL-operator 审计、不动业务数据、不吊销会话，并上报 invalid_actor。
func TestUpdateRole_InvalidActorRejectedBeforeTx(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())
	obs := &fakeAuditObserver{}
	mr, _, revoker := newTestRevoker(t)
	svc, runner, audit := newSvc(r, WithAuditObserver(obs), WithSessionRevoker(revoker))

	_, e := svc.UpdateRole(context.Background(), "not-a-uuid", target.ID.String(), repo.RoleAdmin)
	if !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal, got %+v", e)
	}
	if runner.Calls != 0 {
		t.Fatalf("tx calls = %d, want 0 (rejected before tx)", runner.Calls)
	}
	if len(obs.reasons) != 1 || obs.reasons[0] != auditFailInvalidActor {
		t.Fatalf("observed reasons = %v, want [%s]", obs.reasons, auditFailInvalidActor)
	}
	if target.Role != repo.RoleUser {
		t.Fatal("role changed despite invalid actor")
	}
	if len(audit.Logs) != 0 {
		t.Fatalf("audit logs = %d, want 0 (no NULL-operator rows)", len(audit.Logs))
	}
	if mr.Exists("test:revoke:uid:" + target.ID.String()) {
		t.Error("revocation must not run when the operation is rejected")
	}
}

// TestUpdateRole_TargetNotFoundNoAuditMetric 404 由事务内锁定读决定：不写审计、
// 不记审计失败指标（没有发生审计写入失败），错误码维持 ErrNotFound。
func TestUpdateRole_TargetNotFoundNoAuditMetric(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	obs := &fakeAuditObserver{}
	svc, runner, audit := newSvc(r, WithAuditObserver(obs))

	_, e := svc.UpdateRole(context.Background(), uuid.New().String(), uuid.New().String(), repo.RoleAdmin)
	if !domainerr.IsCode(e, domainerr.CodeNotFound) {
		t.Fatalf("expected not_found, got %+v", e)
	}
	if runner.Calls != 1 {
		t.Fatalf("tx calls = %d, want 1 (404 decided inside tx)", runner.Calls)
	}
	if len(obs.reasons) != 0 {
		t.Fatalf("observed reasons = %v, want none for a business rejection", obs.reasons)
	}
	if len(audit.Logs) != 0 {
		t.Fatalf("audit logs = %d, want 0", len(audit.Logs))
	}
}

// probeError 探测 writeAudit 是否丢弃底层错误链。
type probeError struct{ msg string }

func (e *probeError) Error() string { return e.msg }

// TestWriteAuditKeepsErrorChain 双 %w：errAuditWrite 供 fail-closed 判定，
// 底层错误保留链，方言层才能 errors.As 识别审计 INSERT 自身的 1213（ADR 0003 决策 4）。
func TestWriteAuditKeepsErrorChain(t *testing.T) {
	inner := &probeError{msg: "deadlock 1213"}
	err := writeAudit(context.Background(), &testutil.FakeAuditRepo{Err: inner},
		uuid.New(), uuid.New(), AuditActionUpdateRole, nil, nil)
	if !errors.Is(err, errAuditWrite) {
		t.Fatalf("error = %v, want errAuditWrite in chain", err)
	}
	var probe *probeError
	if !errors.As(err, &probe) || probe != inner {
		t.Fatalf("error chain lost: %v (dialect retry cannot recognize 1213)", err)
	}
}

// TestSetStatus_AuditFailureClearsPendingRevocation 审计失败回滚时，吊销登记也必须回滚：
// 变更没落地，却留下待补偿行会让补偿器去吊销一次不存在的权限变更。
func TestSetStatus_AuditFailureClearsPendingRevocation(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	operator := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000002", time.Now())

	svc, runner, audit := newSvc(r)
	audit.Err = errors.New("audit db is down")

	if _, e := svc.SetStatus(context.Background(), operator.ID.String(), target.ID.String(), repo.StatusDisabled); !domainerr.IsCode(e, domainerr.CodeInternal) {
		t.Fatalf("expected internal (fail-closed), got %+v", e)
	}
	if rows := pendingOf(t, runner).Rows; len(rows) != 0 {
		t.Fatalf("pending revocations after rollback = %d, want 0", len(rows))
	}
}

// TestUpdateRole_NoRevokerReportsNotRevoked 未装配吊销组件时不能假装吊销成功：
// 响应必须为 sessions_revoked=false，且 outbox 行保留给补偿器。
func TestUpdateRole_NoRevokerReportsNotRevoked(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	target := seedUser(r, repo.RoleUser, repo.StatusActive, "13800000001", time.Now())
	svc, runner, _ := newSvc(r)
	pendingRepo := pendingOf(t, runner)

	item, e := svc.UpdateRole(context.Background(), uuid.New().String(), target.ID.String(), repo.RoleAdmin)
	if e != nil {
		t.Fatalf("role change should commit even without a revoker: %+v", e)
	}
	if item.SessionsRevoked == nil || *item.SessionsRevoked {
		t.Fatalf("sessions_revoked = %v, want false", item.SessionsRevoked)
	}
	if _, ok := pendingRepo.Rows[target.ID]; !ok {
		t.Fatal("pending revocation row missing: compensation would never happen")
	}
}

// TestAuthorize_UsesDatabaseState 敏感路由的授权以 DB 为准：
// 正常用户返回当前角色，禁用账号与已删除账号一律拒绝。
func TestAuthorize_UsesDatabaseState(t *testing.T) {
	r := testutil.NewFakeUserRepo()
	admin := seedUser(r, repo.RoleAdmin, repo.StatusActive, "13800000001", time.Now())
	disabled := seedUser(r, repo.RoleAdmin, repo.StatusDisabled, "13800000002", time.Now())
	svc := New(r)

	ctx := context.Background()
	role, e := svc.Authorize(ctx, admin.ID.String())
	if e != nil {
		t.Fatalf("authorize active admin: %+v", e)
	}
	if role != repo.RoleAdmin {
		t.Fatalf("role = %q, want admin", role)
	}

	if _, e := svc.Authorize(ctx, disabled.ID.String()); !domainerr.IsCode(e, domainerr.CodeAccountDisabled) {
		t.Fatalf("disabled account: expected account_disabled, got %+v", e)
	}
	if _, e := svc.Authorize(ctx, uuid.New().String()); !domainerr.IsCode(e, domainerr.CodeUnauthenticated) {
		t.Fatalf("missing account: expected unauthenticated, got %+v", e)
	}
	if _, e := svc.Authorize(ctx, "not-a-uuid"); !domainerr.IsCode(e, domainerr.CodeInvalidArgument) {
		t.Fatalf("malformed id: expected invalid_argument, got %+v", e)
	}
}
