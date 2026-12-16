package session

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	baseservice "backend/internal/service"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func testStore(t *testing.T, multiDevice bool) (*Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	return NewStore(rdb, "test", multiDevice, time.Hour, true), mr
}

func TestStore_MultiDevice_TwoSessions(t *testing.T) {
	store, _ := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, sid1); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(ctx, uid, sid2); err != nil {
		t.Fatal(err)
	}

	if !store.Validate(ctx, uid, sid1) || !store.Validate(ctx, uid, sid2) {
		t.Fatal("both sessions should be valid in multi-device mode")
	}
}

func TestStore_SingleDevice_NewLoginKicksOld(t *testing.T) {
	store, _ := testStore(t, false)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, sid1); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(ctx, uid, sid2); err != nil {
		t.Fatal(err)
	}

	if store.Validate(ctx, uid, sid1) {
		t.Fatal("old session should be invalid after new login in single-device mode")
	}
	if !store.Validate(ctx, uid, sid2) {
		t.Fatal("new session should be valid")
	}
}

func TestStore_RevokeSingleSession_MultiDevice(t *testing.T) {
	store, _ := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	_ = store.Register(ctx, uid, sid1)
	_ = store.Register(ctx, uid, sid2)

	if err := store.Revoke(ctx, uid, sid1); err != nil {
		t.Fatal(err)
	}

	if store.Validate(ctx, uid, sid1) {
		t.Fatal("revoked session should be invalid")
	}
	if !store.Validate(ctx, uid, sid2) {
		t.Fatal("other device session should remain valid")
	}
}

func TestStore_RevokeAll(t *testing.T) {
	store, _ := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	_ = store.Register(ctx, uid, sid1)
	_ = store.Register(ctx, uid, sid2)

	if err := store.RevokeAll(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if store.Validate(ctx, uid, sid1) || store.Validate(ctx, uid, sid2) {
		t.Fatal("all sessions should be revoked")
	}
}

// TestStore_UserIDFormsShareOneKeySpace 验证会话/吊销键不受 UUID 书写形式影响：
// 登录时用 canonical 形式注册，管理端用大写/花括号/urn 形式吊销，也必须命中同一把键。
// 修复前 RevokeAll 会对错误形式的键做 SMembers（返回空集），禁用账号表面成功、旧 token 照样能用。
func TestStore_UserIDFormsShareOneKeySpace(t *testing.T) {
	uid := uuid.New()
	canonical := uid.String()
	forms := []string{
		canonical,
		strings.ToUpper(canonical),
		"{" + canonical + "}",
		"urn:uuid:" + canonical,
	}

	for _, multiDevice := range []bool{true, false} {
		mode := "single-device"
		if multiDevice {
			mode = "multi-device"
		}
		t.Run(mode, func(t *testing.T) {
			for _, form := range forms {
				t.Run(form, func(t *testing.T) {
					store, _ := testStore(t, multiDevice)
					ctx := context.Background()
					sid := NewSessionID()

					if err := store.Register(ctx, canonical, sid); err != nil {
						t.Fatalf("register: %v", err)
					}
					if !store.Validate(ctx, form, sid) {
						t.Fatalf("Validate(%q) = false, want true：读取方形同不一致", form)
					}
					if err := store.RevokeAll(ctx, form); err != nil {
						t.Fatalf("revoke all: %v", err)
					}
					if store.Validate(ctx, canonical, sid) {
						t.Errorf("RevokeAll(%q) 没有吊销用 canonical 形式注册的会话", form)
					}
				})
			}
		})
	}
}

// TestStore_SessionExpiresAbsolutely 固定「绝对过期」语义：
// 同一用户后续登录会顺带续期 sessions:uid 集合，但绝不能复活已到期的旧 sid。
// 修复前 Validate 先看集合成员，集合被续期后旧 sid 会被误判为有效。
func TestStore_SessionExpiresAbsolutely(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := NewStore(rdb, "test", true, time.Hour, false)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, sid1); err != nil {
		t.Fatal(err)
	}

	mr.FastForward(40 * time.Minute)
	// 第二次登录会把 sessions:uid 集合的 TTL 续到「此刻 + 1h」。
	if err := store.Register(ctx, uid, sid2); err != nil {
		t.Fatal(err)
	}

	mr.FastForward(30 * time.Minute) // sid1 已存续 70 分钟，sid2 仅 30 分钟

	if store.Validate(ctx, uid, sid1) {
		t.Error("sid1 已超过绝对 TTL，集合续期不得让它复活")
	}
	if !store.Validate(ctx, uid, sid2) {
		t.Error("sid2 仍在 TTL 内，应判定有效")
	}
	if store.Validate(ctx, "user-2", sid2) {
		t.Error("session 键的 userID 不匹配时必须拒绝")
	}
}

// TestStore_CheckAccess_MergesRevokeAndSessionInOneRoundTrip 固定 P2-11：
// 吊销检查与 session 校验必须合并为一次 MGET，而不是两次独立查询。
func TestStore_CheckAccess_MergesRevokeAndSessionInOneRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := NewStore(rdb, "test", true, time.Hour, true)
	ctx := context.Background()

	sid := NewSessionID()
	if err := store.Register(ctx, "user-1", sid); err != nil {
		t.Fatal(err)
	}

	counter := &commandCounter{}
	rdb.AddHook(counter)

	now := time.Now()
	valid, err := store.CheckAccess(ctx, "user-1", sid, &now)
	if err != nil || !valid {
		t.Fatalf("CheckAccess() = (%v, %v), want (true, nil)", valid, err)
	}
	if counter.total != 1 || counter.last != "mget" {
		t.Fatalf("redis commands = %d (last %q), want exactly 1 mget", counter.total, counter.last)
	}
}

// TestStore_CheckAccess_Scenarios 覆盖吊销、签发时间、session 失效与 userID 形式。
func TestStore_CheckAccess_Scenarios(t *testing.T) {
	uid := uuid.New()
	canonical := uid.String()
	issuedAt := time.Now()

	newStore := func(t *testing.T) (*Store, *miniredis.Miniredis) {
		t.Helper()
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		return NewStore(rdb, "test", true, time.Hour, true), mr
	}

	t.Run("revoke timestamp after issue", func(t *testing.T) {
		store, mr := newStore(t)
		sid := NewSessionID()
		if err := store.Register(context.Background(), canonical, sid); err != nil {
			t.Fatal(err)
		}
		if err := mr.Set("test:revoke:uid:"+canonical, strconv.FormatInt(issuedAt.Add(time.Minute).Unix(), 10)); err != nil {
			t.Fatal(err)
		}
		if valid, _ := store.CheckAccess(context.Background(), canonical, sid, &issuedAt); valid {
			t.Error("token issued before revoke must be rejected")
		}
	})

	t.Run("token issued after revoke", func(t *testing.T) {
		store, mr := newStore(t)
		sid := NewSessionID()
		if err := store.Register(context.Background(), canonical, sid); err != nil {
			t.Fatal(err)
		}
		if err := mr.Set("test:revoke:uid:"+canonical, strconv.FormatInt(issuedAt.Add(-time.Minute).Unix(), 10)); err != nil {
			t.Fatal(err)
		}
		if valid, _ := store.CheckAccess(context.Background(), canonical, sid, &issuedAt); !valid {
			t.Error("token issued after revoke should stay valid")
		}
	})

	t.Run("claim uid forms hit canonical revoke key", func(t *testing.T) {
		store, mr := newStore(t)
		sid := NewSessionID()
		if err := store.Register(context.Background(), canonical, sid); err != nil {
			t.Fatal(err)
		}
		// 边界用毫秒（与 CheckAccess 的口径一致），且晚于会话创建时间。
		if err := mr.Set("test:revoke:uid:"+canonical, strconv.FormatInt(issuedAt.Add(time.Minute).UnixMilli(), 10)); err != nil {
			t.Fatal(err)
		}
		for _, form := range []string{canonical, strings.ToUpper(canonical), "{" + canonical + "}"} {
			if valid, _ := store.CheckAccess(context.Background(), form, sid, &issuedAt); valid {
				t.Errorf("claim uid %q 没有命中 canonical 吊销键", form)
			}
		}
	})

	t.Run("missing session", func(t *testing.T) {
		store, _ := newStore(t)
		if valid, _ := store.CheckAccess(context.Background(), canonical, NewSessionID(), &issuedAt); valid {
			t.Error("unknown session must be rejected")
		}
	})

	t.Run("session bound to another user", func(t *testing.T) {
		store, _ := newStore(t)
		sid := NewSessionID()
		if err := store.Register(context.Background(), canonical, sid); err != nil {
			t.Fatal(err)
		}
		if valid, _ := store.CheckAccess(context.Background(), uuid.New().String(), sid, &issuedAt); valid {
			t.Error("session of another user must be rejected")
		}
	})

	t.Run("redis unavailable returns error", func(t *testing.T) {
		store, mr := newStore(t)
		mr.Close()
		if _, err := store.CheckAccess(context.Background(), canonical, NewSessionID(), &issuedAt); err == nil {
			t.Error("expected error when redis is unavailable so caller can apply failOpen")
		}
	})
}

// commandCounter 统计经 go-redis 发出的命令数，用来断言往返次数。
type commandCounter struct {
	total int
	last  string
}

func (h *commandCounter) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *commandCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.total++
		h.last = cmd.Name()
		return next(ctx, cmd)
	}
}

func (h *commandCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestValidate_FailOpenOnRedisError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := NewStore(rdb, "test", true, time.Hour, true) // fail-open
	ctx := context.Background()

	// 先注册一个 session
	sid := NewSessionID()
	if err := store.Register(ctx, "user-1", sid); err != nil {
		t.Fatal(err)
	}

	// 关闭 Redis 模拟故障
	mr.Close()

	// fail-open：Redis 故障时应放行
	if !store.Validate(ctx, "user-1", sid) {
		t.Error("expected Validate to return true (fail-open) when redis is unavailable")
	}
}

func TestValidate_FailClosedOnRedisError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := NewStore(rdb, "test", true, time.Hour, false) // fail-closed
	ctx := context.Background()

	// 先注册一个 session
	sid := NewSessionID()
	if err := store.Register(ctx, "user-1", sid); err != nil {
		t.Fatal(err)
	}

	// 关闭 Redis 模拟故障
	mr.Close()

	// fail-closed：Redis 故障时应拒绝
	if store.Validate(ctx, "user-1", sid) {
		t.Error("expected Validate to return false (fail-closed) when redis is unavailable")
	}
}

// ── 单设备模式的并发登录：同一时刻最多一个有效会话 ─────────────────────────────

// TestStore_SingleDevice_InterleavedRegisterLeavesOneValidSession 是本轮上报缺陷的回归用例。
//
// Register 修复前是「RevokeAll → SET session → SET active」三条独立命令，两个并发登录可以交错成
//
//	A: RevokeAll(无旧会话)  B: RevokeAll(无旧会话)  A: SET session:A
//	B: SET session:B        A: SET active:A         B: SET active:B
//
// 结束时 session:A 与 session:B 两个键都存在，而 Validate 只检查 session 键，于是两个会话同时有效。
// 这里直接构造该交错结束后的 Redis 状态（不依赖 goroutine 调度，可稳定复现），
// 并要求「活动指针之外的历史 session 键一律不算有效」。
func TestStore_SingleDevice_InterleavedRegisterLeavesOneValidSession(t *testing.T) {
	store, mr := testStore(t, false)
	ctx := context.Background()
	uid := uuid.New().String()
	sidA, sidB := NewSessionID(), NewSessionID()

	// 复刻交错结果：两个 session 键都在，活动指针最终落在后一次登录的 B 上。
	for _, sid := range []string{sidA, sidB} {
		if err := mr.Set(store.sessionKey(sid), baseservice.CanonicalUserID(uid)); err != nil {
			t.Fatalf("seed session key: %v", err)
		}
	}
	if err := mr.Set(store.activeSessionKey(uid), sidB); err != nil {
		t.Fatalf("seed active pointer: %v", err)
	}

	if store.Validate(ctx, uid, sidA) {
		t.Error("残留的旧 session 键不得通过校验：单设备模式同一时刻只能有一个有效会话")
	}
	if !store.Validate(ctx, uid, sidB) {
		t.Error("活动指针指向的会话应当有效")
	}

	now := time.Now()
	if ok, err := store.CheckAccess(ctx, uid, sidA, &now); err != nil || ok {
		t.Errorf("CheckAccess(旧会话) = (%v, %v)，want (false, nil)", ok, err)
	}
	if ok, err := store.CheckAccess(ctx, uid, sidB, &now); err != nil || !ok {
		t.Errorf("CheckAccess(活动会话) = (%v, %v)，want (true, nil)", ok, err)
	}
}

// TestStore_SingleDevice_ConcurrentRegisterKeepsSingleSession 用真实并发压同一个不变量：
// 任意时刻（以及全部完成之后）最多只有一个 sid 能通过校验，且旧会话键被原子清理掉。
//
// 说明：go test -race 抓不到修复前的缺陷——问题不在共享内存，而在 Redis 多条命令之间的窗口，
// 所以这里断言的是「结果状态」而不是数据竞态。
func TestStore_SingleDevice_ConcurrentRegisterKeepsSingleSession(t *testing.T) {
	store, mr := testStore(t, false)
	ctx := context.Background()
	uid := uuid.New().String()

	const workers = 16
	sids := make([]string, workers)
	for i := range sids {
		sids[i] = NewSessionID()
	}

	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for _, sid := range sids {
		wg.Add(1)
		go func(sid string) {
			defer wg.Done()
			<-start
			if err := store.Register(ctx, uid, sid); err != nil {
				errs <- err
			}
		}(sid)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Register: %v", err)
	}

	valid := 0
	for _, sid := range sids {
		if store.Validate(ctx, uid, sid) {
			valid++
		}
	}
	if valid != 1 {
		t.Fatalf("有效会话数 = %d，want 1（并发登录不得留下多个有效会话）", valid)
	}

	// 原子清理的直接证据：指针之外不应残留 session 键（每次登录都在同一段原子操作里删旧建新）。
	prefix := store.prefix + ":session:"
	var leftovers []string
	for _, key := range mr.Keys() {
		if strings.HasPrefix(key, prefix) {
			leftovers = append(leftovers, key)
		}
	}
	if len(leftovers) != 1 {
		t.Fatalf("残留 session 键 %d 个，want 1：%v", len(leftovers), leftovers)
	}
}

// TestStore_SingleDevice_RevokeOnlyClearsOwnPointer 验证登出旧会话不会误删当前会话的指针。
func TestStore_SingleDevice_RevokeOnlyClearsOwnPointer(t *testing.T) {
	store, _ := testStore(t, false)
	ctx := context.Background()
	uid := "user-1"
	sid1, sid2 := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, sid1); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(ctx, uid, sid2); err != nil {
		t.Fatal(err)
	}

	// 旧设备（sid1）登出：它已经不是活动会话，不能把 sid2 的指针一起删掉。
	if err := store.Revoke(ctx, uid, sid1); err != nil {
		t.Fatalf("Revoke(old session): %v", err)
	}
	if !store.Validate(ctx, uid, sid2) {
		t.Fatal("登出旧会话不得影响当前活动会话")
	}

	// 当前设备登出：会话与指针都应清理。
	if err := store.Revoke(ctx, uid, sid2); err != nil {
		t.Fatalf("Revoke(active session): %v", err)
	}
	if store.Validate(ctx, uid, sid2) {
		t.Fatal("登出当前会话后必须立即失效")
	}
}

// TestStore_SingleDevice_RevokeAllInvalidatesWithoutPointer 验证全量吊销（改密/禁用）
// 即使 session 键仍残留，也会因为指针被删而立刻失效。
func TestStore_SingleDevice_RevokeAllInvalidatesWithoutPointer(t *testing.T) {
	store, mr := testStore(t, false)
	ctx := context.Background()
	uid := "user-1"
	sid := NewSessionID()

	if err := store.Register(ctx, uid, sid); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeAll(ctx, uid); err != nil {
		t.Fatalf("RevokeAll: %v", err)
	}
	if store.Validate(ctx, uid, sid) {
		t.Fatal("RevokeAll 后会话必须失效")
	}

	// 再补一个「只剩 session 键、没有指针」的残留场景：依然不得放行。
	if err := mr.Set(store.sessionKey(sid), baseservice.CanonicalUserID(uid)); err != nil {
		t.Fatal(err)
	}
	if store.Validate(ctx, uid, sid) {
		t.Fatal("缺少活动指针的 session 键不得通过校验")
	}
}

// TestStore_Revoke_ReportsRedisFailure 固定吊销路径的错误契约：吊销是安全关键操作
// （改密、禁用账号、登出），任何底层 Redis 失败都必须返回给调用方去记日志/告警，
// 不能因为「读不到活动指针」就当成「本来就没有会话」返回 nil。
//
// 修复前单设备分支是 Get → Del 两条独立命令，且 `if err == nil && active != ""` 把读失败
// 与「无指针」合并处理，Redis 故障时最终返回 nil：调用方以为旧会话已作废，实际它还能用到 TTL 结束。
func TestStore_Revoke_ReportsRedisFailure(t *testing.T) {
	for _, multiDevice := range []bool{false, true} {
		mode := "single-device"
		if multiDevice {
			mode = "multi-device"
		}
		t.Run(mode, func(t *testing.T) {
			store, mr := testStore(t, multiDevice)
			ctx := context.Background()
			uid := "user-1"
			sid := NewSessionID()

			if err := store.Register(ctx, uid, sid); err != nil {
				t.Fatalf("Register: %v", err)
			}
			mr.Close() // 注入 Redis 故障

			if err := store.Revoke(ctx, uid, sid); err == nil {
				t.Error("Revoke 在 Redis 故障时必须返回错误")
			}
			if err := store.RevokeAll(ctx, uid); err == nil {
				t.Error("RevokeAll 在 Redis 故障时必须返回错误")
			}
		})
	}
}

// ── 多设备模式的注册/吊销交错：不得留下无法吊销的孤儿会话 ───────────────────────

// blockingHook 在匹配到指定命令时阻塞，用于把「多条命令之间的窗口」变成可复现的时序。
// 注意它阻塞在命令真正执行之前：因此匹配「删索引」的 DEL，就能精确停在
// 「已经读完索引成员、还没删索引」的那一刻——正是上报的交错窗口。
type blockingHook struct {
	match   func(redis.Cmder) bool
	hit     func()
	release <-chan struct{}
}

func (h *blockingHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *blockingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.match(cmd) {
			h.hit()
			<-h.release
		}
		return next(ctx, cmd)
	}
}

func (h *blockingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestStore_MultiDevice_RegisterDuringRevokeAllStaysRevocable 复现并锁定上报的交错缺陷。
//
// 旧实现 RevokeAll 是「SMEMBERS → 逐个 DEL 会话键 → DEL 索引」三条命令。若并发登录在
// SMEMBERS 之后、DEL 索引之前完成（写 session 键 + SADD 索引），索引会被整把删掉，
// 新会话的键却还在：它不在索引里，后续 RevokeAll 看不到它，改密/禁用也吊销不掉，
// 而 RevokeAll 仍然返回 nil。索引是唯一的枚举来源，漂移后没有任何兜底。
//
// 现在两种模式都收敛成单条 Lua，Go 侧不再出现「删索引」这一 DEL，窗口随之消失；
// 用例保留这条固定交错：把实现改回多步后，hook 会命中、断言会转红。
func TestStore_MultiDevice_RegisterDuringRevokeAllStaysRevocable(t *testing.T) {
	store, mr := testStore(t, true)
	ctx := context.Background()
	uid := uuid.New().String()
	sidOld, sidNew := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, sidOld); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	setKey := store.userSessionsKey(uid)

	var once sync.Once
	window := make(chan struct{})
	release := make(chan struct{})
	store.rdb.AddHook(&blockingHook{
		match: func(cmd redis.Cmder) bool {
			if cmd.Name() != "del" {
				return false
			}
			for _, arg := range cmd.Args()[1:] {
				if key, ok := arg.(string); ok && key == setKey {
					return true
				}
			}
			return false
		},
		hit:     func() { once.Do(func() { close(window) }) },
		release: release,
	})

	revoked := make(chan error, 1)
	go func() { revoked <- store.RevokeAll(ctx, uid) }()

	select {
	case <-window:
		// 命中窗口：索引已读完、尚未删除，此刻让并发登录完成注册。
		if err := store.Register(ctx, uid, sidNew); err != nil {
			t.Fatalf("并发 Register: %v", err)
		}
		close(release)
	case <-time.After(200 * time.Millisecond):
		// 原子实现不会有这个窗口（Go 侧不发删索引的 DEL），登记照常进行。
		close(release)
		if err := store.Register(ctx, uid, sidNew); err != nil {
			t.Fatalf("并发 Register: %v", err)
		}
	}

	if err := <-revoked; err != nil {
		t.Fatalf("RevokeAll: %v", err)
	}

	// 再来一次全量吊销：任何会话都不得「有效但不在索引中」。
	if err := store.RevokeAll(ctx, uid); err != nil {
		t.Fatalf("second RevokeAll: %v", err)
	}

	for name, sid := range map[string]string{"旧会话": sidOld, "并发新会话": sidNew} {
		if store.Validate(ctx, uid, sid) {
			t.Errorf("%s 在两次 RevokeAll 之后仍然有效：注册与吊销交错把它漏在了索引外", name)
		}
		if mr.Exists(store.sessionKey(sid)) {
			t.Errorf("%s 的 session 键残留（无索引可达，只能等 TTL）", name)
		}
	}
	if mr.Exists(setKey) {
		t.Error("索引键在 RevokeAll 之后仍然存在")
	}
}

// sessionCreatedMs 读会话值里的创建时间（Unix 毫秒）：测试用它构造精确的吊销边界，
// 不依赖 sleep 猜时序。
func sessionCreatedMs(t *testing.T, mr *miniredis.Miniredis, sid string) int64 {
	t.Helper()
	raw, err := mr.Get("test:session:" + sid)
	if err != nil {
		t.Fatalf("read session %s: %v", sid, err)
	}
	sep := strings.LastIndexByte(raw, '|')
	if sep < 0 {
		t.Fatalf("session value %q 缺少创建时间戳", raw)
	}
	ms, err := strconv.ParseInt(raw[sep+1:], 10, 64)
	if err != nil {
		t.Fatalf("parse created time %q: %v", raw, err)
	}
	return ms
}

// TestStore_MultiDevice_RevokeAllBeforeKeepsNewerSessions 按边界吊销只删旧会话：
// 补偿重试与多副本重复执行都不能踢掉权限变更之后的新登录。
func TestStore_MultiDevice_RevokeAllBeforeKeepsNewerSessions(t *testing.T) {
	store, mr := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"
	oldSid, newSid := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, oldSid); err != nil {
		t.Fatal(err)
	}
	cutoff := time.UnixMilli(sessionCreatedMs(t, mr, oldSid))

	time.Sleep(5 * time.Millisecond)
	if err := store.Register(ctx, uid, newSid); err != nil {
		t.Fatal(err)
	}

	if err := store.RevokeAllBefore(ctx, uid, cutoff); err != nil {
		t.Fatalf("RevokeAllBefore: %v", err)
	}

	if store.Validate(ctx, uid, oldSid) {
		t.Error("session created at the boundary survived")
	}
	if !store.Validate(ctx, uid, newSid) {
		t.Error("session created after the boundary was revoked")
	}
	members, err := mr.SMembers("test:sessions:uid:" + uid)
	if err != nil {
		t.Fatalf("read session index: %v", err)
	}
	if len(members) != 1 || members[0] != newSid {
		t.Errorf("session index = %v, want only the new session", members)
	}
}

// TestStore_SingleDevice_RevokeAllBeforeKeepsNewerSession 单设备模式同理：
// 指针指向的会话若创建于边界之后，必须原样保留。
func TestStore_SingleDevice_RevokeAllBeforeKeepsNewerSession(t *testing.T) {
	store, mr := testStore(t, false)
	ctx := context.Background()
	uid := "user-1"
	oldSid, newSid := NewSessionID(), NewSessionID()

	if err := store.Register(ctx, uid, oldSid); err != nil {
		t.Fatal(err)
	}
	cutoff := time.UnixMilli(sessionCreatedMs(t, mr, oldSid))

	time.Sleep(5 * time.Millisecond)
	if err := store.Register(ctx, uid, newSid); err != nil {
		t.Fatal(err)
	}

	if err := store.RevokeAllBefore(ctx, uid, cutoff); err != nil {
		t.Fatalf("RevokeAllBefore: %v", err)
	}
	if !store.Validate(ctx, uid, newSid) {
		t.Fatal("active session created after the boundary was revoked")
	}
	if !mr.Exists("test:active_session:uid:" + uid) {
		t.Fatal("active pointer was cleared for a newer session")
	}

	// 边界推进到新会话本身时必须能吊销它（否则「禁用账号」无法即时生效）。
	newCutoff := time.UnixMilli(sessionCreatedMs(t, mr, newSid))
	if err := store.RevokeAllBefore(ctx, uid, newCutoff); err != nil {
		t.Fatalf("RevokeAllBefore(new): %v", err)
	}
	if store.Validate(ctx, uid, newSid) {
		t.Fatal("active session at the boundary survived")
	}
	if mr.Exists("test:active_session:uid:" + uid) {
		t.Fatal("active pointer left dangling after revocation")
	}
}

// TestStore_RevokeAllBefore_LegacyValueIsRevoked 历史数据的会话值只有 uid（没有创建时间），
// 必须按「最旧」处理：宁可可吊销，也不能让旧会话逃过权限变更。
func TestStore_RevokeAllBefore_LegacyValueIsRevoked(t *testing.T) {
	store, mr := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"
	sid := NewSessionID()

	// 直接写旧格式（纯 uid）+ 索引成员，模拟升级前遗留的会话。
	if err := mr.Set("test:session:"+sid, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := mr.SAdd("test:sessions:uid:"+uid, sid); err != nil {
		t.Fatal(err)
	}

	if err := store.RevokeAllBefore(ctx, uid, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatalf("RevokeAllBefore: %v", err)
	}
	if store.Validate(ctx, uid, sid) {
		t.Fatal("legacy session value escaped the boundary")
	}
}

// TestStore_CheckAccess_SameSecondNewLogin 用固定时钟精确构造「边界 .100、会话 .500」：
// 会话创建时间与 access token 的秒级 iat 同秒，但会话在边界之后创建。
// 必须同时满足 Validate 通过、CheckAccess 通过——按 iat 比较的旧实现会拒绝，
// 表现为「会话有效却拿不到鉴权」，且原票不会自愈。
func TestStore_CheckAccess_SameSecondNewLogin(t *testing.T) {
	store, mr := testStore(t, true)
	ctx := context.Background()
	uid := "user-1"

	base := time.Date(2026, 12, 16, 12, 0, 0, int(100*time.Millisecond), time.UTC)

	// 旧会话创建于边界时刻（.100），必须被吊销。
	store.now = func() time.Time { return base }
	oldSid := NewSessionID()
	if err := store.Register(ctx, uid, oldSid); err != nil {
		t.Fatal(err)
	}

	// 新登录发生在同一秒内的 .500：必须完全不受吊销影响。
	store.now = func() time.Time { return base.Add(400 * time.Millisecond) }
	newSid := NewSessionID()
	if err := store.Register(ctx, uid, newSid); err != nil {
		t.Fatal(err)
	}

	if err := store.RevokeAllBefore(ctx, uid, base); err != nil {
		t.Fatalf("RevokeAllBefore: %v", err)
	}
	// revoke:uid 由 Revoker 写入同一个毫秒边界，这里直接写同值。
	if err := mr.Set("test:revoke:uid:"+uid, strconv.FormatInt(base.UnixMilli(), 10)); err != nil {
		t.Fatal(err)
	}

	// access token 的 iat 只有秒级精度，正好是边界所在的那一秒。
	iat := time.Unix(base.Unix(), 0)

	if !store.Validate(ctx, uid, newSid) {
		t.Fatal("session created after the boundary was revoked")
	}
	valid, err := store.CheckAccess(ctx, uid, newSid, &iat)
	if err != nil {
		t.Fatalf("CheckAccess: %v", err)
	}
	if !valid {
		t.Fatal("同秒内边界之后的新登录被拒绝：会话有效却拿不到鉴权（P3 回归）")
	}

	if valid, err := store.CheckAccess(ctx, uid, oldSid, &iat); err != nil || valid {
		t.Fatalf("边界时刻的旧会话: valid=%v err=%v, want 拒绝", valid, err)
	}
}
