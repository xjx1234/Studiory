//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/repo"

	"golang.org/x/crypto/bcrypt"
)

func TestSeedCLI(t *testing.T) {
	binary := buildCommand(t, "./cmd/seed")
	const password = "SeedTest123!"
	run := func(phone, pass string, wantExit int, wantText string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := testCommand(ctx, binary, args...)
		cmd.Env = append(cmd.Env, "SEED_ADMIN_PHONE="+phone, "SEED_ADMIN_PASSWORD="+pass)
		out, err := cmd.CombinedOutput()
		if pass != "" && bytes.Contains(out, []byte(pass)) {
			t.Fatal("seed printed the password")
		}
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if cmd.ProcessState.ExitCode() != wantExit || !strings.Contains(string(out), wantText) {
			t.Fatalf("seed exit=%d, want %d and %q: %s", cmd.ProcessState.ExitCode(), wantExit, wantText, out)
		}
	}
	users := e2eStore.Users()
	phone := uniquePhone()
	for _, weak := range []string{"short1", "onlyletters", "12345678", strings.Repeat("a1", 36) + "x"} {
		run(phone, weak, 1, "admin 密码须为")
	}
	run(phone, "", 1, "必须提供")
	run("", password, 1, "至少提供一个")
	if _, err := users.GetByPhone(t.Context(), phone); !errors.Is(err, repo.ErrNotFound) {
		t.Fatalf("invalid seed wrote a user: %v", err)
	}

	email := "seed-" + phone + "@example.com"
	run("+86 "+phone, password, 0, "创建成功", "--email="+strings.ToUpper(email), "--nickname=seed-first")
	admin, err := users.GetByPhone(t.Context(), phone)
	if err != nil {
		t.Fatal(err)
	}
	if admin.Role != repo.RoleAdmin || admin.Email == nil || *admin.Email != email || admin.PasswordHash == nil {
		t.Fatal("seed did not create the normalized admin account")
	}
	cost, err := bcrypt.Cost([]byte(*admin.PasswordHash))
	if err != nil || cost != auth.PasswordHashCost {
		t.Fatalf("seed hash cost=%d: %v", cost, err)
	}
	run("", "Different123!", 0, "跳过创建", "--email="+email, "--nickname=seed-second")
	again, err := users.GetByEmail(t.Context(), email)
	if err != nil || again.ID != admin.ID || again.Nickname != "seed-first" || again.PasswordHash == nil || *again.PasswordHash != *admin.PasswordHash {
		t.Fatalf("repeated seed changed existing admin: %v", err)
	}
	logged := loginOn(t, e2eRouter, phone, password)
	if logged.User.ID != admin.ID.String() || logged.User.Role != repo.RoleAdmin {
		t.Fatal("seeded admin login mismatch")
	}

	normal := uniquePhone()
	u, err := users.Create(t.Context(), &repo.CreateUserParams{Phone: &normal, Nickname: "regular", Role: repo.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	run(normal, password, 1, "非 admin")
	existing, err := users.GetByID(t.Context(), u.ID)
	if err != nil || existing.Role != repo.RoleUser || existing.PasswordHash != nil {
		t.Fatalf("seed modified a regular user: %v", err)
	}
}
