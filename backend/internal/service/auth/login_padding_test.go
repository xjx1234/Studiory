package authservice

import (
	"context"
	"os"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/repo"
	"backend/internal/service/domainerr"
	"backend/internal/testutil"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// TestMain 把登录失败填充的默认预算置零：单测不需要真实等待，
// 验证填充行为的用例会显式注入预算、时钟与 sleeper。
func TestMain(m *testing.M) {
	loginFailureFloorDefault = 0
	os.Exit(m.Run())
}

// padProbe 是测试用的时间接缝：loginNow 第一次返回起点，之后返回「已消耗 work」，
// loginSleep 只记录目标时长而不真的睡，因此断言不依赖真实时间。
type padProbe struct {
	base  time.Time
	work  time.Duration
	calls int
	slept []time.Duration
}

func installPadProbe(svc *AuthServiceImpl, floor, work time.Duration) *padProbe {
	p := &padProbe{base: time.Unix(1700000000, 0), work: work}
	svc.loginFailureFloor = floor
	svc.loginNow = func() time.Time {
		p.calls++
		if p.calls == 1 {
			return p.base
		}
		return p.base.Add(p.work)
	}
	svc.loginSleep = func(_ context.Context, d time.Duration) {
		p.slept = append(p.slept, d)
	}
	return p
}

func seedUserWithoutPassword(t *testing.T, fakeRepo *testutil.FakeUserRepo, phone string) *repo.User {
	t.Helper()
	phonePtr := phone
	id := uuid.New()
	u := &repo.User{
		ID:           id,
		Phone:        &phonePtr,
		PasswordHash: nil, // 纯 OAuth 账号
		Nickname:     "无密码",
		Role:         repo.RoleUser,
		Status:       repo.StatusActive,
	}
	fakeRepo.Users[id] = u
	return u
}

// TestLoginFailurePaddingEqualizesBranches 三条失败分支（账号不存在 / 无密码 / 密码错误）
// 都必须补齐到同一个固定预算：目标延迟 = 已消耗时间 + sleep = floor。
func TestLoginFailurePaddingEqualizesBranches(t *testing.T) {
	const (
		floor = 900 * time.Millisecond
		work  = 120 * time.Millisecond // 模拟低 cost hash 比较/查询已消耗的时间
	)

	cases := []struct {
		name  string
		setup func(t *testing.T, fakeRepo *testutil.FakeUserRepo) *auth.LoginRequest
	}{
		{
			name: "账号不存在",
			setup: func(t *testing.T, fakeRepo *testutil.FakeUserRepo) *auth.LoginRequest {
				return passwordLoginReq("13800007000", "whatever")
			},
		},
		{
			name: "账号无密码",
			setup: func(t *testing.T, fakeRepo *testutil.FakeUserRepo) *auth.LoginRequest {
				seedUserWithoutPassword(t, fakeRepo, "13800007001")
				return passwordLoginReq("13800007001", "whatever")
			},
		},
		{
			name: "密码错误（存量低 cost hash）",
			setup: func(t *testing.T, fakeRepo *testutil.FakeUserRepo) *auth.LoginRequest {
				seedUserWithCost(t, fakeRepo, "13800007002", "correct", bcrypt.MinCost)
				return passwordLoginReq("13800007002", "wrong")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeRepo := testutil.NewFakeUserRepo()
			req := tc.setup(t, fakeRepo)

			_, rdb := newTestRDB(t)
			svc := bfSvc(t, fakeRepo, rdb)
			probe := installPadProbe(svc, floor, work)

			_, e := svc.Login(context.Background(), req)
			if e == nil || !domainerr.IsCode(e, domainerr.CodeInvalidCredentials) {
				t.Fatalf("expected ErrInvalidCredentials, got %+v", e)
			}
			if len(probe.slept) != 1 {
				t.Fatalf("sleeper called %d times, want exactly 1", len(probe.slept))
			}
			if target := work + probe.slept[0]; target != floor {
				t.Fatalf("target latency = %s, want %s (equal for every failure branch)", target, floor)
			}
		})
	}
}

// TestLoginFailurePaddingSkipsWhenFloorAlreadyExceeded 已消耗时间达到预算时不再 sleep：
// 慢机型上硬等只会延长响应，且此时差异已经不可控（由日志暴露）。
func TestLoginFailurePaddingSkipsWhenFloorAlreadyExceeded(t *testing.T) {
	const floor = 300 * time.Millisecond

	fakeRepo := testutil.NewFakeUserRepo()
	seedUserWithCost(t, fakeRepo, "13800007010", "correct", bcrypt.MinCost)

	_, rdb := newTestRDB(t)
	svc := bfSvc(t, fakeRepo, rdb)
	probe := installPadProbe(svc, floor, floor+50*time.Millisecond)

	_, e := svc.Login(context.Background(), passwordLoginReq("13800007010", "wrong"))
	if e == nil {
		t.Fatal("expected failure response")
	}
	if len(probe.slept) != 0 {
		t.Fatalf("sleeper called %d times, want 0 when the budget is already exceeded", len(probe.slept))
	}
}

// TestLoginSuccessDoesNotPad 成功路径不填充：响应码已能区分成败，不该额外增加延迟。
func TestLoginSuccessDoesNotPad(t *testing.T) {
	const floor = 900 * time.Millisecond

	fakeRepo := testutil.NewFakeUserRepo()
	seedUserWithCost(t, fakeRepo, "13800007020", "correct", bcryptCost)

	_, rdb := newTestRDB(t)
	svc := bfSvc(t, fakeRepo, rdb)
	probe := installPadProbe(svc, floor, 0)

	if _, e := svc.Login(context.Background(), passwordLoginReq("13800007020", "correct")); e != nil {
		t.Fatalf("login failed: %+v", e)
	}
	if len(probe.slept) != 0 {
		t.Fatalf("success path must not sleep, got %v", probe.slept)
	}
}

// TestLoginFailureFloorIsConservative 守住文档里的不变量：
// T 必须明显大于「慢机型上一次目标 cost 比较 + DB/Redis + 调度抖动」。
// 这里只做常数级校验（不测真实耗时）：一旦有人调高 auth.PasswordHashCost，
// 这条断言会提醒必须重新校准 T。
func TestLoginFailureFloorIsConservative(t *testing.T) {
	if LoginFailureFloor < 1*time.Second {
		t.Fatalf("LoginFailureFloor = %s 过小：cost %d 在慢机型上的一次比较上界 + DB/Redis 已接近该量级，填充会被穿透；请重新校准",
			LoginFailureFloor, auth.PasswordHashCost)
	}
	if auth.PasswordHashCost > 12 && LoginFailureFloor < 1500*time.Millisecond {
		t.Fatalf("PasswordHashCost 已提到 %d，但 LoginFailureFloor 仍是 %s：调高 cost 必须同步上调 T",
			auth.PasswordHashCost, LoginFailureFloor)
	}
}
