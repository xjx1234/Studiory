//go:build integration

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// 编译真实入口（不是 go run 的包装进程）。子进程只读取临时目录里的 base.yaml，
// 不继承宿主的应用配置、.env 或数据库地址，避免 Seed 写入开发者的数据库。
func buildCommand(t *testing.T, pkg string) string {
	t.Helper()
	// loadDotEnv 也会检查 ../.env，确保父目录同样由本测试独占。
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "program")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", path, pkg)
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	base, err := os.ReadFile("../config/base.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "base.yaml"), base, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = filepath.Dir(path)
	cmd.Env = []string{
		"APP_ENV=test", "CONFIG_PATH=" + cmd.Dir, "GIN_MODE=release",
		"DB_DRIVER=" + e2eDBDriver, "DATABASE_URL=" + e2eApp.Cfg.DatabaseURL,
		"REDIS_URL=" + e2eApp.Cfg.RedisURL, "REDIS_KEY_PREFIX=" + e2eApp.Cfg.RedisKeyPrefix,
		"JWT_SECRET=" + e2eApp.Cfg.JWTSecret, "AUTH_REDIS_FAIL_OPEN=false",
	}
	return cmd
}
