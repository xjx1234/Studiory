package revocation

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/session"
	"backend/internal/testutil"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// newTestRevoker 装配真实会话存储 + miniredis，覆盖吊销与补偿的完整链路。
func newTestRevoker(t *testing.T) (*miniredis.Miniredis, *session.Store, *Revoker) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	sessions := session.NewStore(rdb, "test", true, time.Hour, true)
	return mr, sessions, NewRevoker(sessions, rdb, "test", time.Hour)
}

// sessionCreatedMs 直接读 Redis 里的会话值，取出创建时间（Unix 毫秒）。
// 测试用它构造「恰好把某个会话判定为旧会话」的边界，避免依赖 sleep 造时序。
func sessionCreatedMs(t *testing.T, mr *miniredis.Miniredis, sid string) int64 {
	t.Helper()
	raw, err := mr.Get("test:session:" + sid)
	if err != nil {
		t.Fatalf("read session %s: %v", sid, err)
	}
	sep := strings.LastIndexByte(raw, '|')
	if sep < 0 {
		t.Fatalf("session value %q 缺少创建时间，按边界吊销无从判断新旧", raw)
	}
	ms, err := strconv.ParseInt(raw[sep+1:], 10, 64)
	if err != nil {
		t.Fatalf("parse session created time %q: %v", raw, err)
	}
	return ms
}

func mustRegister(t *testing.T, sessions *session.Store, uid, sid string) {
	t.Helper()
	if err := sessions.Register(context.Background(), uid, sid); err != nil {
		t.Fatalf("register session: %v", err)
	}
}

// TestCompensator_RetryKeepsSessionsCreatedAfterBoundary 是 P2 的回归：
// 吊销成功但 outbox 清理失败 → 用户重新登录 → 重试必须只作用于旧边界，
// 不能把新登录的合法会话一起踢掉。
func TestCompensator_RetryKeepsSessionsCreatedAfterBoundary(t *testing.T) {
	ctx := context.Background()
	mr, sessions, revoker := newTestRevoker(t)
	pending := testutil.NewFakePendingRevocationRepo()
	compensator := NewCompensator(pending, revoker)

	uid := uuid.New().String()
	oldSid := session.NewSessionID()
	mustRegister(t, sessions, uid, oldSid)

	// 边界取旧会话自己的创建时间：它能被这一步吊销，而之后创建的一定不能被吊销。
	boundary := time.UnixMilli(sessionCreatedMs(t, mr, oldSid))
	if _, err := pending.Upsert(ctx, uuid.MustParse(uid), boundary); err != nil {
		t.Fatalf("upsert pending: %v", err)
	}

	// 第一轮：Redis 吊销成功，但 outbox 行没删掉（行保留 = 下一轮会重试）。
	pending.FailDelete = errors.New("db is down")
	stats := compensator.ReconcileOnce(ctx)
	if stats.Failed != 1 || stats.Revoked != 0 {
		t.Fatalf("first reconcile stats = %+v, want failed=1 revoked=0", stats)
	}
	if sessions.Validate(ctx, uid, oldSid) {
		t.Fatal("old session survived the first revocation")
	}
	pending.FailDelete = nil
	// 删除失败会按 P2 的规则退避；把这条任务拉回「已到期」，模拟时间推进。
	pending.Rows[uuid.MustParse(uid)].NextAttemptAt = time.Now().Add(-time.Second)

	// 用户重新登录：新会话创建时间晚于边界。
	time.Sleep(5 * time.Millisecond)
	newSid := session.NewSessionID()
	mustRegister(t, sessions, uid, newSid)

	// 第二轮：同一任务重试，边界不应漂移到执行时刻。
	stats = compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 || stats.Failed != 0 {
		t.Fatalf("retry stats = %+v, want revoked=1 failed=0", stats)
	}
	if !sessions.Validate(ctx, uid, newSid) {
		t.Fatal("retry revoked a session created after the task boundary（权限变更后重新登录被误踢）")
	}
	if len(pending.Rows) != 0 {
		t.Fatalf("pending rows = %d, want 0 after successful compensation", len(pending.Rows))
	}

	// revoke:uid 也必须固定在任务边界上（毫秒），不能随重试漂移到执行时刻。
	if got, err := mr.Get("test:revoke:uid:" + uid); err != nil {
		t.Fatalf("revoke key missing: %v", err)
	} else if got != strconv.FormatInt(boundary.UnixMilli(), 10) {
		t.Fatalf("revoke boundary = %s, want %d（重试不得把边界推到执行时刻）", got, boundary.UnixMilli())
	}
	// 新会话在边界之后创建：即使 token 的 iat 被截断到秒，CheckAccess 也必须放行。
	iat := time.Now()
	if valid, err := sessions.CheckAccess(ctx, uid, newSid, &iat); err != nil || !valid {
		t.Fatalf("fresh token: valid=%v err=%v, want accepted", valid, err)
	}
	// 旧会话已被删除，其 token 无论 iat 多新都必须拒绝。
	if valid, err := sessions.CheckAccess(ctx, uid, oldSid, &iat); err != nil || valid {
		t.Fatalf("old session token: valid=%v err=%v, want rejected", valid, err)
	}
}

// TestCheckAccess_SameSecondNewLoginIsAccepted 的确定性版本在 internal/session
// （TestStore_CheckAccess_SameSecondNewLogin）：那里可以注入固定时钟，
// 精确构造「边界 .100、会话 .500」，不依赖真实时间的毫秒落点。

// TestCompensator_DeleteFailureAlsoBacksOff 是 P2（删除失败）的回归：
// 删除失败也必须推进 next_attempt_at，否则这一行永远排在最前面，饿死后面的任务。
//
// 前置条件必须确定：两条任务的到期时间显式拉开（stuck 更早），并固定补偿器时钟，
// 否则「第一轮取到谁」取决于 map 迭代顺序与运行耗时，用例会随机失败。
func TestCompensator_DeleteFailureAlsoBacksOff(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	stuck := uuid.New()
	healthy := uuid.New()
	base := testutil.NewFakePendingRevocationRepo()
	for _, row := range []struct {
		id       uuid.UUID
		boundary time.Time
	}{
		{stuck, fixedNow.Add(-2 * time.Minute)},
		{healthy, fixedNow.Add(-time.Minute)},
	} {
		if _, err := base.Upsert(ctx, row.id, row.boundary); err != nil {
			t.Fatalf("upsert %v: %v", row.id, err)
		}
	}

	repo := &deleteFailsForRepo{FakePendingRevocationRepo: base, userID: stuck}
	compensator := NewCompensator(repo, hookRevoker{fn: func(context.Context, string, time.Time) error {
		return nil // 吊销本身都成功，只有 stuck 的删除失败
	}}, WithBatch(1))
	compensator.now = func() time.Time { return fixedNow }

	stats := compensator.ReconcileOnce(ctx)
	if stats.Failed != 1 || stats.Revoked != 0 {
		t.Fatalf("round1 stats = %+v, want failed=1 revoked=0（最先到期的必须是 stuck）", stats)
	}
	row := base.Rows[stuck]
	if row == nil || row.Attempts != 1 {
		t.Fatalf("stuck row = %+v, want attempts=1", row)
	}
	if !row.NextAttemptAt.After(fixedNow) {
		t.Fatalf("删除失败没有退避：next_attempt_at=%v", row.NextAttemptAt)
	}

	// 第二轮：删除失败的这一条未到期，健康任务必须被处理。
	stats = compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 {
		t.Fatalf("round2 stats = %+v, want revoked=1（删除失败的任务饿死了后续任务）", stats)
	}
	if base.Rows[healthy] != nil {
		t.Fatal("healthy task was not cleared")
	}
}

// deleteFailsForRepo 只让指定用户的 Delete 失败。
type deleteFailsForRepo struct {
	*testutil.FakePendingRevocationRepo
	userID uuid.UUID
}

func (r *deleteFailsForRepo) Delete(ctx context.Context, userID, requestID uuid.UUID) error {
	if userID == r.userID {
		return errors.New("outbox delete failed")
	}
	return r.FakePendingRevocationRepo.Delete(ctx, userID, requestID)
}

// hookRevoker 在真正吊销前后插入回调，用于模拟「处理旧任务期间又发生了新变更」。
type hookRevoker struct {
	fn func(ctx context.Context, userID string, boundary time.Time) error
}

func (h hookRevoker) RevokeUser(ctx context.Context, userID string, boundary time.Time) error {
	return h.fn(ctx, userID, boundary)
}

// TestCompensator_StaleTaskDoesNotDeleteNewerRequest 是 P1 的回归：
// 旧任务收尾时若版本已推进，它的 Delete 必须变成空操作，不能删掉新的吊销请求。
func TestCompensator_StaleTaskDoesNotDeleteNewerRequest(t *testing.T) {
	ctx := context.Background()
	mr, sessions, revoker := newTestRevoker(t)
	pending := testutil.NewFakePendingRevocationRepo()
	uid := uuid.New().String()
	uidUUID := uuid.MustParse(uid)

	oldSid := session.NewSessionID()
	mustRegister(t, sessions, uid, oldSid)
	first, err := pending.Upsert(ctx, uidUUID, time.UnixMilli(sessionCreatedMs(t, mr, oldSid)))
	if err != nil {
		t.Fatalf("upsert first: %v", err)
	}
	if first.Version != 1 {
		t.Fatalf("first version = %d, want 1", first.Version)
	}

	// 旧任务执行吊销时，用户重新登录并发生了第二次权限变更（登记新任务）。
	type newerTask struct {
		requestID uuid.UUID
		sid       string
	}
	var second *newerTask
	revokerHook := hookRevoker{fn: func(ctx context.Context, userID string, boundary time.Time) error {
		if userID == uid && second == nil {
			if err := revoker.RevokeUser(ctx, userID, boundary); err != nil {
				return err
			}
			time.Sleep(5 * time.Millisecond)
			newSid := session.NewSessionID()
			mustRegister(t, sessions, uid, newSid)
			task, err := pending.Upsert(ctx, uidUUID, time.UnixMilli(sessionCreatedMs(t, mr, newSid)))
			if err != nil {
				return err
			}
			second = &newerTask{requestID: task.RequestID, sid: newSid}
			return nil
		}
		return revoker.RevokeUser(ctx, userID, boundary)
	}}
	compensator := NewCompensator(pending, revokerHook)

	// 第一轮：旧任务吊销旧会话后收尾，Delete 带的是旧版本 → 必须保留下新请求。
	stats := compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 {
		t.Fatalf("first reconcile stats = %+v, want revoked=1", stats)
	}
	if second == nil {
		t.Fatal("test precondition broken: 并发新变更没有发生")
	}
	row, ok := pending.Rows[uidUUID]
	if !ok {
		t.Fatal("旧任务的 Delete 删掉了新吊销请求：新会话从此没人吊销")
	}
	if row.RequestID != second.requestID {
		t.Fatalf("pending request = %v, want %v", row.RequestID, second.requestID)
	}
	// 新会话创建于旧边界之后：第一轮不得动它（动它就是 P2 那个误踢）。
	if !sessions.Validate(ctx, uid, second.sid) {
		t.Fatal("旧任务误删了边界之后创建的会话")
	}

	// 第二轮：新任务按自己的边界生效，新会话被吊销。
	stats = compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 {
		t.Fatalf("second reconcile stats = %+v, want revoked=1", stats)
	}
	if len(pending.Rows) != 0 {
		t.Fatalf("pending rows = %d, want 0", len(pending.Rows))
	}
	if sessions.Validate(ctx, uid, second.sid) {
		t.Fatal("new session survived the newer revocation task")
	}
}

// TestCompensator_FailingTaskDoesNotStarveOthers 是 P3 的回归：
// 最早的任务持续失败时，后面的健康任务仍必须被处理（批次=1 也能轮到）。
func TestCompensator_FailingTaskDoesNotStarveOthers(t *testing.T) {
	ctx := context.Background()
	pending := testutil.NewFakePendingRevocationRepo()
	now := time.Now()

	failing := uuid.New()
	healthy := uuid.New()
	if _, err := pending.Upsert(ctx, failing, now.Add(-2*time.Minute)); err != nil {
		t.Fatalf("upsert failing: %v", err)
	}
	if _, err := pending.Upsert(ctx, healthy, now.Add(-time.Minute)); err != nil {
		t.Fatalf("upsert healthy: %v", err)
	}

	var calls []string
	compensator := NewCompensator(pending, hookRevoker{fn: func(_ context.Context, userID string, _ time.Time) error {
		calls = append(calls, userID)
		if userID == failing.String() {
			return errors.New("redis still down for this shard")
		}
		return nil
	}}, WithBatch(1))

	stats := compensator.ReconcileOnce(ctx)
	if stats.Pending != 1 || stats.Failed != 1 {
		t.Fatalf("round1 stats = %+v, want pending=1 failed=1（只处理最早一条）", stats)
	}
	if row := pending.Rows[failing]; row == nil || row.Attempts != 1 {
		t.Fatalf("failing row = %+v, want attempts=1", row)
	} else if !row.NextAttemptAt.After(now) {
		t.Fatalf("failing row next_attempt_at = %v, want 退避到未来", row.NextAttemptAt)
	}

	// 第二轮：失败任务未到期，不再占用名额，健康任务必须被处理。
	stats = compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 {
		t.Fatalf("round2 stats = %+v, want revoked=1（健康任务被失败任务饿死）", stats)
	}
	if len(pending.Rows) != 1 || pending.Rows[healthy] != nil {
		t.Fatalf("pending rows = %d, want 只剩失败任务", len(pending.Rows))
	}
}

// TestCompensator_RunStopsOnContextCancel 后台循环必须能被关闭流程取消，
// 否则 App.Close 关掉 DB/Redis 后它还会继续访问；Done() 必须在退出时关闭，
// App.Close 依赖它判断「在途补偿真的结束了」。
func TestCompensator_RunStopsOnContextCancel(t *testing.T) {
	_, _, revoker := newTestRevoker(t)
	pending := testutil.NewFakePendingRevocationRepo()
	compensator := NewCompensator(pending, revoker, WithInterval(10*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	go compensator.Run(ctx)

	cancel()
	select {
	case <-compensator.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancel")
	}
}

// blockingListRepo 让 List 阻塞到 ctx 结束，模拟 Redis/DB 半死不活的一轮。
type blockingListRepo struct {
	*testutil.FakePendingRevocationRepo
}

func (r *blockingListRepo) List(ctx context.Context, _ time.Time, _ int) ([]*repo.PendingRevocation, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestCompensator_RoundTimeoutBoundsOneRound 验证单轮补偿有独立超时：
// 没有它时一轮会跟着 background ctx 无限期挂住，拖住停机等待。
func TestCompensator_RoundTimeoutBoundsOneRound(t *testing.T) {
	pending := &blockingListRepo{FakePendingRevocationRepo: testutil.NewFakePendingRevocationRepo()}
	compensator := NewCompensator(pending, hookRevoker{fn: func(context.Context, string, time.Time) error {
		return nil
	}}, WithRoundTimeout(20*time.Millisecond))

	start := time.Now()
	compensator.reconcile(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("reconcile 未受单轮超时约束，耗时 %v", elapsed)
	}
}

// recordingObserver 记录补偿器上报的积压量与处置结果。
type recordingObserver struct {
	pending, due int64
	batch        int
	sampledAt    time.Time
	results      []string
}

func (o *recordingObserver) ObserveRevocationBatchSize(size int) { o.batch = size }
func (o *recordingObserver) ObserveRevocationBacklog(total, due int64, at time.Time) {
	o.pending, o.due, o.sampledAt = total, due, at
}

func (o *recordingObserver) ObserveRevocationReconcile(result string) {
	o.results = append(o.results, result)
}

// TestCompensator_ObserverReportsPendingAndResults 验证积压量与重试结果都进入指标：
// 没有这套信号时，补偿长期失败只能靠日志发现。
func TestCompensator_ObserverReportsPendingAndResults(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New()
	base := testutil.NewFakePendingRevocationRepo()
	if _, err := base.Upsert(ctx, uid, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	obs := &recordingObserver{}
	compensator := NewCompensator(base, hookRevoker{fn: func(context.Context, string, time.Time) error {
		return nil
	}}, WithObserver(obs))

	stats := compensator.ReconcileOnce(ctx)
	if stats.Revoked != 1 {
		t.Fatalf("stats = %+v, want revoked=1", stats)
	}
	if obs.pending != 1 {
		t.Fatalf("pending = %d, want 1", obs.pending)
	}
	if len(obs.results) != 1 || obs.results[0] != "revoked" {
		t.Fatalf("results = %v, want [revoked]", obs.results)
	}

	// 清理失败必须单独计数：它和「吊销失败」的处置动作完全不同。
	if _, err := base.Upsert(ctx, uuid.New(), time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	base.FailDelete = errors.New("db is down")
	obs.results = nil
	if stats := compensator.ReconcileOnce(ctx); stats.Failed != 1 {
		t.Fatalf("stats = %+v, want failed=1", stats)
	}
	if len(obs.results) != 1 || obs.results[0] != "clear_failed" {
		t.Fatalf("results = %v, want [clear_failed]", obs.results)
	}
}

func TestCompensatorBacklogIncludesDeferredAndBeyondBatch(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	pending := testutil.NewFakePendingRevocationRepo()
	for i := 0; i < 170; i++ {
		boundary := now
		if i >= 150 {
			boundary = now.Add(time.Minute)
		}
		if _, err := pending.Upsert(ctx, uuid.New(), boundary); err != nil {
			t.Fatal(err)
		}
	}
	obs := &recordingObserver{}
	c := NewCompensator(pending, hookRevoker{fn: func(context.Context, string, time.Time) error { return nil }}, WithObserver(obs))
	c.now = func() time.Time { return now }
	for _, want := range []struct {
		total, due int64
		batch      int
	}{{170, 150, 100}, {70, 50, 50}, {20, 0, 0}, {20, 20, 20}, {0, 0, 0}} {
		stats := c.ReconcileOnce(ctx)
		if stats.Err != nil || stats.Revoked != want.batch || obs.pending != want.total || obs.due != want.due || obs.batch != want.batch || !obs.sampledAt.Equal(now) {
			t.Fatalf("want %+v, got stats=%+v obs=%+v", want, stats, obs)
		}
		if want.total == 20 && want.due == 0 {
			now = now.Add(time.Minute) // 退避结束后，下一轮再清空。
		}
	}
}

type failingCountsRepo struct {
	*testutil.FakePendingRevocationRepo
	calls int
}

func (p *failingCountsRepo) Counts(context.Context, time.Time) (int64, int64, error) {
	p.calls++
	return 0, 0, errors.New("counts unavailable")
}

func TestCompensatorCountsFailureDoesNotBlockRevocation(t *testing.T) {
	p := &failingCountsRepo{FakePendingRevocationRepo: testutil.NewFakePendingRevocationRepo()}
	c := NewCompensator(p, hookRevoker{fn: func(context.Context, string, time.Time) error { return nil }})
	c.ReconcileOnce(t.Context())
	if p.calls != 0 {
		t.Fatal("metrics disabled: unexpected counts query")
	}
	old := time.Unix(123, 0)
	obs := &recordingObserver{pending: 42, due: 23, sampledAt: old}
	c.observer = obs
	if _, err := p.Upsert(t.Context(), uuid.New(), old); err != nil {
		t.Fatal(err)
	}
	stats := c.ReconcileOnce(t.Context())
	if stats.Err != nil || stats.Revoked != 1 || p.calls != 1 || obs.batch != 1 || obs.pending != 42 || obs.due != 23 || !obs.sampledAt.Equal(old) {
		t.Fatalf("counts failure must not block work or reset gauges: stats=%+v obs=%+v", stats, obs)
	}
}
