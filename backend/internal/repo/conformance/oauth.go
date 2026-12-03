//go:build integration

package conformance

import (
	"context"
	"errors"
	"testing"

	"backend/internal/repo"

	"github.com/google/uuid"
)

func testOAuthCreateAndGet(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	oauth := env.Storage.OAuth()

	openID := uuid.NewString()
	created, err := oauth.CreateOAuth(ctx, u.ID, "wechat", openID)
	if err != nil {
		t.Fatalf("CreateOAuth: %v", err)
	}
	if created.UserID != u.ID {
		t.Errorf("CreateOAuth UserID = %v, want %v", created.UserID, u.ID)
	}

	got, err := oauth.GetOAuth(ctx, "wechat", openID)
	if err != nil {
		t.Fatalf("GetOAuth: %v", err)
	}
	if got.OpenID != openID {
		t.Errorf("GetOAuth OpenID = %q, want %q", got.OpenID, openID)
	}

	gotUser, err := oauth.GetUserByOAuth(ctx, "wechat", openID)
	if err != nil {
		t.Fatalf("GetUserByOAuth: %v", err)
	}
	if gotUser.ID != u.ID {
		t.Errorf("GetUserByOAuth ID = %v, want %v", gotUser.ID, u.ID)
	}
}

func testOAuthDuplicate(t *testing.T, env Env) {
	ctx := context.Background()
	u := createUser(t, env, repo.RoleUser)
	oauth := env.Storage.OAuth()

	openID := uuid.NewString()
	if _, err := oauth.CreateOAuth(ctx, u.ID, "google", openID); err != nil {
		t.Fatalf("first CreateOAuth: %v", err)
	}
	if _, err := oauth.CreateOAuth(ctx, u.ID, "google", openID); !errors.Is(err, repo.ErrAlreadyExists) {
		t.Errorf("duplicate oauth error = %v, want ErrAlreadyExists", err)
	}
}

func testOAuthNotFoundMapping(t *testing.T, env Env) {
	ctx := context.Background()
	oauth := env.Storage.OAuth()
	openID := uuid.NewString()

	if _, err := oauth.GetOAuth(ctx, "apple", openID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetOAuth(random) error = %v, want ErrNotFound", err)
	}
	if _, err := oauth.GetUserByOAuth(ctx, "apple", openID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("GetUserByOAuth(random) error = %v, want ErrNotFound", err)
	}
}

// testWithUserOAuthTxCommit 验证 users 与 user_oauth 同事务提交：回调返回后，
// 两条记录都必须对事务外的连接可见（含 OAuth JOIN）。
func testWithUserOAuthTxCommit(t *testing.T, env Env) {
	ctx := context.Background()
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	const provider = "wechat"
	openID := uuid.NewString()

	var userID uuid.UUID
	err := env.Storage.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    &phone,
			Email:    &email,
			Nickname: "tx-user",
			Role:     repo.RoleUser,
		})
		if err != nil {
			return err
		}
		userID = u.ID
		_, err = oauth.CreateOAuth(ctx, u.ID, provider, openID)
		return err
	})
	if err != nil {
		t.Fatalf("WithUserOAuthTx: %v", err)
	}
	if userID == uuid.Nil {
		t.Fatal("WithUserOAuthTx callback did not run")
	}

	got, err := env.Storage.Users().GetByID(ctx, userID)
	if err != nil {
		t.Fatalf("GetByID after commit: %v", err)
	}
	if got.Email == nil || *got.Email != email {
		t.Errorf("committed user email = %v, want %q", got.Email, email)
	}
	if _, err := env.Storage.Users().GetByPhone(ctx, phone); err != nil {
		t.Errorf("GetByPhone after commit: %v", err)
	}
	if _, err := env.Storage.Users().GetByEmail(ctx, email); err != nil {
		t.Errorf("GetByEmail after commit: %v", err)
	}

	link, err := env.Storage.OAuth().GetOAuth(ctx, provider, openID)
	if err != nil {
		t.Fatalf("GetOAuth after commit: %v", err)
	}
	if link.UserID != userID {
		t.Errorf("GetOAuth UserID = %v, want %v", link.UserID, userID)
	}
	byOAuth, err := env.Storage.OAuth().GetUserByOAuth(ctx, provider, openID)
	if err != nil {
		t.Fatalf("GetUserByOAuth after commit: %v", err)
	}
	if byOAuth.ID != userID {
		t.Errorf("GetUserByOAuth ID = %v, want %v", byOAuth.ID, userID)
	}
}

// testWithUserOAuthTxRollback 验证回调报错时用户与 OAuth 绑定一起回滚，
// 不会留下“有用户、没绑定”或相反状态。
func testWithUserOAuthTxRollback(t *testing.T, env Env) {
	ctx := context.Background()
	sentinel := errors.New("rollback please")
	phone := uniquePhone()
	email := uuid.NewString() + "@example.com"
	const provider = "wechat"
	openID := uuid.NewString()

	err := env.Storage.WithUserOAuthTx(ctx, func(users repo.UserRepo, oauth repo.OAuthRepo) error {
		u, err := users.Create(ctx, &repo.CreateUserParams{
			Phone:    &phone,
			Email:    &email,
			Nickname: "tx-rollback",
			Role:     repo.RoleUser,
		})
		if err != nil {
			return err
		}
		if _, err := oauth.CreateOAuth(ctx, u.ID, provider, openID); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithUserOAuthTx err = %v, want sentinel", err)
	}

	if _, err := env.Storage.Users().GetByPhone(ctx, phone); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByPhone err = %v", err)
	}
	if _, err := env.Storage.Users().GetByEmail(ctx, email); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("user row survived rollback: GetByEmail err = %v", err)
	}
	if _, err := env.Storage.OAuth().GetOAuth(ctx, provider, openID); !errors.Is(err, repo.ErrNotFound) {
		t.Errorf("oauth row survived rollback: err = %v", err)
	}
}
