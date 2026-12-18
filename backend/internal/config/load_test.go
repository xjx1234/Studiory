package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setEnvs 是 t.Setenv 的批量封装，测试结束后自动恢复。
func setEnvs(t *testing.T, envs map[string]string) {
	t.Helper()
	for k, v := range envs {
		t.Setenv(k, v)
	}
}

// mustLoad 调用 Load 并在出错时立即失败。
func mustLoad(t *testing.T) *Config {
	t.Helper()
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return cfg
}

func TestLoad_ReadsFromEnvironmentVariables(t *testing.T) {
	// 隔离真实 backend/config 目录，避免受本机/CI 上已存在的 yaml 文件影响。
	t.Setenv("CONFIG_PATH", t.TempDir())

	setEnvs(t, map[string]string{
		"APP_ENV":                    "development",
		"SERVER_ADDR":                ":9090",
		"SERVER_READ_HEADER_TIMEOUT": "5s",
		"SERVER_READ_TIMEOUT":        "15s",
		"SERVER_WRITE_TIMEOUT":       "30s",
		"SERVER_IDLE_TIMEOUT":        "120s",
		"DATABASE_URL":               "postgres://custom-url",
		"REDIS_URL":                  "redis://custom-url",
		"JWT_SECRET":                 "env-secret",
		"JWT_ACCESS_TTL":             "1h",
		"JWT_REFRESH_TTL":            "168h",
		"AUTH_MOCK_CODE_ENABLED":     "true",
		"AUTH_MULTI_DEVICE_ENABLED":  "false",
		"AUTH_REDIS_FAIL_OPEN":       "false",
		"RATE_LIMIT_PER_MINUTE":      "100",
		"RATE_LIMIT_USER_PER_MINUTE": "200",
		"METRICS_ENABLED":            "true",
		"TRACING_ENABLED":            "true",
		"TRACING_SERVICE_NAME":       "studiory-test",
		"TRACING_ENDPOINT":           "collector:4318",
		"TRACING_INSECURE":           "false",
		"TRACING_SAMPLE_RATIO":       "0.25",
		"OAUTH_DEV_MODE":             "true",
		"OAUTH_PROVIDERS":            "wechat,apple,google",
		"CORS_ALLOW_ORIGINS":         "https://a.com,https://b.com",
		"CORS_ALLOW_CREDENTIALS":     "true",
	})

	cfg := mustLoad(t)

	if cfg.AppEnv != "development" {
		t.Errorf("AppEnv = %q, want development", cfg.AppEnv)
	}
	if cfg.ServerAddr != ":9090" {
		t.Errorf("ServerAddr = %q, want :9090", cfg.ServerAddr)
	}
	if cfg.ServerReadHeaderTimeout != 5*time.Second {
		t.Errorf("ServerReadHeaderTimeout = %v, want 5s", cfg.ServerReadHeaderTimeout)
	}
	if cfg.DatabaseURL != "postgres://custom-url" {
		t.Errorf("DatabaseURL = %q, want postgres://custom-url (DATABASE_URL should take priority)", cfg.DatabaseURL)
	}
	if cfg.RedisURL != "redis://custom-url" {
		t.Errorf("RedisURL = %q, want redis://custom-url (REDIS_URL should take priority)", cfg.RedisURL)
	}
	if cfg.JWTSecret != "env-secret" {
		t.Errorf("JWTSecret = %q, want env-secret", cfg.JWTSecret)
	}
	if cfg.JWTAccessTokenTTL != time.Hour {
		t.Errorf("JWTAccessTokenTTL = %v, want 1h", cfg.JWTAccessTokenTTL)
	}
	if !cfg.AuthMockCodeEnabled {
		t.Error("AuthMockCodeEnabled = false, want true")
	}
	if cfg.AuthMultiDeviceEnabled {
		t.Error("AuthMultiDeviceEnabled = true, want false")
	}
	if cfg.AuthRedisFailOpen {
		t.Error("AuthRedisFailOpen = true, want false")
	}
	if cfg.RateLimitPerMinute != 100 {
		t.Errorf("RateLimitPerMinute = %d, want 100", cfg.RateLimitPerMinute)
	}
	if cfg.RateLimitUserPerMinute != 200 {
		t.Errorf("RateLimitUserPerMinute = %d, want 200", cfg.RateLimitUserPerMinute)
	}
	if !cfg.MetricsEnabled {
		t.Error("MetricsEnabled = false, want true")
	}
	if !cfg.TracingEnabled {
		t.Error("TracingEnabled = false, want true")
	}
	if cfg.TracingServiceName != "studiory-test" {
		t.Errorf("TracingServiceName = %q, want studiory-test", cfg.TracingServiceName)
	}
	if cfg.TracingEndpoint != "collector:4318" {
		t.Errorf("TracingEndpoint = %q, want collector:4318", cfg.TracingEndpoint)
	}
	if cfg.TracingInsecure {
		t.Error("TracingInsecure = true, want false")
	}
	if cfg.TracingSampleRatio != 0.25 {
		t.Errorf("TracingSampleRatio = %v, want 0.25", cfg.TracingSampleRatio)
	}
	if !cfg.OAuthDevMode {
		t.Error("OAuthDevMode = false, want true")
	}
	want := []string{"wechat", "apple", "google"}
	if !equalStringSlices(cfg.OAuthProviders, want) {
		t.Errorf("OAuthProviders = %v, want %v", cfg.OAuthProviders, want)
	}
	wantOrigins := []string{"https://a.com", "https://b.com"}
	if !equalStringSlices(cfg.CORSAllowOrigins, wantOrigins) {
		t.Errorf("CORSAllowOrigins = %v, want %v", cfg.CORSAllowOrigins, wantOrigins)
	}
	if !cfg.CORSAllowCredentials {
		t.Error("CORSAllowCredentials = false, want true")
	}
}

func TestLoad_DatabaseURLFallsBackToComponents(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	setEnvs(t, map[string]string{
		"DB_HOST":     "db.internal",
		"DB_PORT":     "5432",
		"DB_USER":     "app",
		"DB_PASSWORD": "s3cr3t",
		"DB_NAME":     "appdb",
		"DB_SSL_MODE": "require",
		"REDIS_HOST":  "redis.internal",
		"REDIS_PORT":  "6379",
	})

	cfg := mustLoad(t)

	want := "postgres://app:s3cr3t@db.internal:5432/appdb?sslmode=require"
	if cfg.DatabaseURL != want {
		t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, want)
	}
}

func TestLoad_RedisURLFallsBackToComponents(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	setEnvs(t, map[string]string{
		"REDIS_HOST":     "redis.internal",
		"REDIS_PORT":     "6379",
		"REDIS_PASSWORD": "r3dis",
		"REDIS_DB":       "3",
	})

	cfg := mustLoad(t)

	want := "redis://:r3dis@redis.internal:6379/3"
	if cfg.RedisURL != want {
		t.Errorf("RedisURL = %q, want %q", cfg.RedisURL, want)
	}
}

func TestLoad_AuthRateLimitEnvBinding(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	t.Setenv("RATE_LIMIT_AUTH_PER_MINUTE", "7")

	cfg := mustLoad(t)

	if cfg.RateLimitAuthPerMinute != 7 {
		t.Errorf("RateLimitAuthPerMinute = %d, want 7 (env binding)", cfg.RateLimitAuthPerMinute)
	}
	if got := cfg.AuthRateLimitPerMinuteOrDefault(); got != 7 {
		t.Errorf("AuthRateLimitPerMinuteOrDefault() = %d, want 7", got)
	}
}

func TestAuthRateLimitPerMinuteOrDefault(t *testing.T) {
	// 未配置时必须有严格默认值，不能退回公共桶的 120。
	if got := (&Config{}).AuthRateLimitPerMinuteOrDefault(); got != 20 {
		t.Errorf("default auth rate limit = %d, want 20", got)
	}
	if got := (&Config{RateLimitAuthPerMinute: 5}).AuthRateLimitPerMinuteOrDefault(); got != 5 {
		t.Errorf("configured auth rate limit = %d, want 5", got)
	}
}

func TestLoad_RateLimitUserPerMinuteFallsBackWhenUnset(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	t.Setenv("RATE_LIMIT_PER_MINUTE", "90")
	// 不设置 RATE_LIMIT_USER_PER_MINUTE，期望回落到 RATE_LIMIT_PER_MINUTE。

	cfg := mustLoad(t)

	if cfg.RateLimitUserPerMinute != 90 {
		t.Errorf("RateLimitUserPerMinute = %d, want 90 (fallback to RateLimitPerMinute)", cfg.RateLimitUserPerMinute)
	}
}

func TestLoad_RateLimitRedisStrictDefaultsAndOverrides(t *testing.T) {
	t.Run("production defaults to strict", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		t.Setenv("APP_ENV", "production")

		cfg := mustLoad(t)
		if !cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = false in production without override, want true")
		}
	})

	t.Run("production can opt out explicitly for compatibility", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		t.Setenv("APP_ENV", "production")
		t.Setenv("RATE_LIMIT_REDIS_STRICT", "false")

		cfg := mustLoad(t)
		if cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = true when RATE_LIMIT_REDIS_STRICT=false, want false")
		}
	})

	t.Run("development defaults to non-strict and allows opt-in", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		t.Setenv("APP_ENV", "development")

		cfg := mustLoad(t)
		if cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = true in development by default, want false")
		}

		t.Setenv("RATE_LIMIT_REDIS_STRICT", "true")
		cfg = mustLoad(t)
		if !cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = false when RATE_LIMIT_REDIS_STRICT=true, want true")
		}
	})

	t.Run("production with real base.yaml only (no production.yaml) stays strict", func(t *testing.T) {
		dir := t.TempDir()
		rawBase, err := os.ReadFile(filepath.Join("..", "..", "config", "base.yaml"))
		if err != nil {
			t.Fatalf("read repo base.yaml: %v", err)
		}
		writeYAML(t, dir, "base.yaml", string(rawBase))

		t.Setenv("CONFIG_PATH", dir)
		t.Setenv("APP_ENV", "production")

		cfg := mustLoad(t)
		if !cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = false when loading base.yaml without production.yaml in production, want true")
		}
	})

	t.Run("local.yaml app.env=production without APP_ENV defaults to strict and respects explicit false", func(t *testing.T) {
		dir := t.TempDir()
		rawBase, err := os.ReadFile(filepath.Join("..", "..", "config", "base.yaml"))
		if err != nil {
			t.Fatalf("read repo base.yaml: %v", err)
		}
		writeYAML(t, dir, "base.yaml", string(rawBase))
		writeYAML(t, dir, "local.yaml", "app:\n  env: production\n")

		t.Setenv("CONFIG_PATH", dir)
		// 先用 t.Setenv 登记自动恢复，再 Unsetenv 确保本用例期间系统环境变量 APP_ENV 未设置。
		t.Setenv("APP_ENV", "")
		_ = os.Unsetenv("APP_ENV")

		cfg := mustLoad(t)
		if !cfg.IsProd() {
			t.Fatalf("cfg.IsProd() = false (AppEnv=%q), want true from local.yaml", cfg.AppEnv)
		}
		if !cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = false when app.env=production only in local.yaml, want true")
		}

		// 不影响显式 false（不论来自 yaml 还是环境变量）。
		writeYAML(t, dir, "local.yaml", "app:\n  env: production\nrate_limit:\n  redis_strict: false\n")
		cfg = mustLoad(t)
		if cfg.RateLimitRedisStrict {
			t.Fatal("RateLimitRedisStrict = true when local.yaml explicitly sets false, want false")
		}
	})

	t.Run("invalid RATE_LIMIT_REDIS_STRICT fails Load instead of silently disabling strict mode", func(t *testing.T) {
		for _, bad := range []string{"treu", "yes", "invalid", ""} {
			t.Setenv("CONFIG_PATH", t.TempDir())
			t.Setenv("APP_ENV", "production")
			t.Setenv("RATE_LIMIT_REDIS_STRICT", bad)

			if _, err := Load(); err == nil {
				t.Errorf("Load() succeeded for invalid RATE_LIMIT_REDIS_STRICT=%q, want error", bad)
			}
		}
	})

	t.Run("invalid rate_limit.redis_strict in yaml fails Load", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "base.yaml", "rate_limit:\n  redis_strict: treu\n")
		t.Setenv("CONFIG_PATH", dir)
		t.Setenv("APP_ENV", "production")

		if _, err := Load(); err == nil {
			t.Fatal("Load() succeeded for invalid yaml rate_limit.redis_strict=\"treu\", want error")
		}
	})
}

func TestLoad_YAMLLayersMergeWithCorrectPriority(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "base.yaml", `
database:
  host: base-host
  port: "5432"
app:
  env: development
`)
	writeYAML(t, dir, "development.yaml", `
database:
  host: dev-host
`)
	writeYAML(t, dir, "local.yaml", `
database:
  host: local-host
`)

	t.Setenv("CONFIG_PATH", dir)
	t.Setenv("APP_ENV", "development")

	cfg := mustLoad(t)

	// local.yaml 优先级最高，应覆盖 development.yaml 和 base.yaml 的同名字段。
	if cfg.DBHost != "local-host" {
		t.Errorf("DBHost = %q, want local-host (local.yaml should win)", cfg.DBHost)
	}
	// 未被覆盖的字段应保留 base.yaml 的值。
	if cfg.DBPort != "5432" {
		t.Errorf("DBPort = %q, want 5432 (from base.yaml)", cfg.DBPort)
	}
}

func TestLoad_EnvironmentVariableOverridesYAML(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "base.yaml", `
database:
  host: base-host
`)
	writeYAML(t, dir, "local.yaml", `
database:
  host: local-host
`)

	t.Setenv("CONFIG_PATH", dir)
	t.Setenv("DB_HOST", "env-host")

	cfg := mustLoad(t)

	if cfg.DBHost != "env-host" {
		t.Errorf("DBHost = %q, want env-host (环境变量应拥有最高优先级)", cfg.DBHost)
	}
}

// TestLoad_TrustedProxies 校验 app.trusted_proxies 支持环境变量逗号列表与 yaml 列表，
// 且默认（未配置）为「不信任任何代理」。
func TestLoad_TrustedProxies(t *testing.T) {
	t.Run("from environment", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		t.Setenv("SERVER_TRUSTED_PROXIES", "10.0.0.0/8, 192.168.1.10")

		cfg := mustLoad(t)
		want := []string{"10.0.0.0/8", "192.168.1.10"}
		if !equalStringSlices(cfg.ServerTrustedProxies, want) {
			t.Errorf("ServerTrustedProxies = %v, want %v", cfg.ServerTrustedProxies, want)
		}
	})

	t.Run("from yaml list", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "base.yaml", `
app:
  trusted_proxies:
    - 10.0.0.0/8
    - fd00::/64
`)
		t.Setenv("CONFIG_PATH", dir)

		cfg := mustLoad(t)
		want := []string{"10.0.0.0/8", "fd00::/64"}
		if !equalStringSlices(cfg.ServerTrustedProxies, want) {
			t.Errorf("ServerTrustedProxies = %v, want %v", cfg.ServerTrustedProxies, want)
		}
	})

	t.Run("defaults to trust no proxy", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())

		cfg := mustLoad(t)
		if len(cfg.ServerTrustedProxies) != 0 {
			t.Errorf("ServerTrustedProxies = %v, want empty (不信任任何代理)", cfg.ServerTrustedProxies)
		}
	})
}

func TestLoad_DefaultsToDevelopmentWhenAppEnvUnset(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	t.Setenv("APP_ENV", "") // 显式置空，避免受宿主机真实环境变量影响

	cfg := mustLoad(t)

	if !cfg.IsDev() {
		t.Errorf("expected IsDev() to be true when APP_ENV is unset, AppEnv = %q", cfg.AppEnv)
	}
}

// TestLoad_InvalidYAMLFailsFast 确认语法错误不会再被静默吞掉。
// base.yaml 与 local.yaml 各自覆盖一次，避免只修了第一层。
func TestLoad_InvalidYAMLFailsFast(t *testing.T) {
	t.Run("base.yaml", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "base.yaml", "database: [unclosed\n")
		t.Setenv("CONFIG_PATH", dir)
		t.Setenv("APP_ENV", "development")

		if _, err := Load(); err == nil {
			t.Fatal("Load() should fail on invalid base.yaml, got nil error")
		}
	})

	t.Run("local.yaml", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "base.yaml", "app:\n  env: development\n")
		writeYAML(t, dir, "local.yaml", "app: {env: broken\n")
		t.Setenv("CONFIG_PATH", dir)
		t.Setenv("APP_ENV", "development")

		if _, err := Load(); err == nil {
			t.Fatal("Load() should fail on invalid local.yaml, got nil error")
		}
	})
}

func TestLoad_TracingSampleRatioNaNRejectedByValidate(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())

	setEnvs(t, map[string]string{
		"APP_ENV":                    "development",
		"SERVER_ADDR":                ":8080",
		"SERVER_READ_HEADER_TIMEOUT": "5s",
		"SERVER_READ_TIMEOUT":        "15s",
		"SERVER_WRITE_TIMEOUT":       "30s",
		"SERVER_IDLE_TIMEOUT":        "120s",
		"SERVER_REQUEST_TIMEOUT":     "5s",
		"DATABASE_URL":               "postgres://postgres:password@localhost:5432/app?sslmode=disable",
		"REDIS_URL":                  "redis://localhost:6379/0",
		"REDIS_KEY_PREFIX":           "app",
		"REDIS_READ_TIMEOUT":         "3s",
		"REDIS_WRITE_TIMEOUT":        "3s",
		"JWT_SECRET":                 "dev-secret-change-in-production",
		"JWT_ACCESS_TTL":             "30m",
		"JWT_REFRESH_TTL":            "168h",
		"RATE_LIMIT_PER_MINUTE":      "60",
		"CORS_ALLOW_ORIGINS":         "https://example.com",
		"TRACING_ENABLED":            "true",
		"TRACING_SERVICE_NAME":       "studiory-api",
		"TRACING_ENDPOINT":           "collector:4318",
		"TRACING_SAMPLE_RATIO":       "NaN",
	})

	cfg := mustLoad(t)
	if !math.IsNaN(cfg.TracingSampleRatio) {
		t.Fatalf("TracingSampleRatio = %v, want NaN（环境变量字符串应由 ParseFloat 解析为 NaN）", cfg.TracingSampleRatio)
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate() should reject NaN tracing.sample_ratio")
	}
	if !strings.Contains(err.Error(), "tracing.sample_ratio") {
		t.Fatalf("Validate() error = %v, want mention of tracing.sample_ratio", err)
	}
}

func TestLoad_JWTKeysFromYAMLAndEnv(t *testing.T) {
	t.Run("yaml map", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, dir, "base.yaml", `
app:
  env: development
jwt:
  active_kid: k2
  keys:
    k1: first-secret-key-for-testing-32bytes
    k2: second-secret-key-for-testing-32byte
  access_ttl: 30m
  refresh_ttl: 168h
`)
		t.Setenv("CONFIG_PATH", dir)
		cfg := mustLoad(t)
		if cfg.JWTActiveKID != "k2" {
			t.Fatalf("JWTActiveKID = %q, want k2", cfg.JWTActiveKID)
		}
		if len(cfg.JWTKeys) != 2 || cfg.JWTKeys["k1"] == "" || cfg.JWTKeys["k2"] == "" {
			t.Fatalf("unexpected JWTKeys: %+v", cfg.JWTKeys)
		}
	})

	t.Run("env k=v list", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		setEnvs(t, map[string]string{
			"JWT_ACTIVE_KID": "k2",
			"JWT_KEYS":       "k2=new-secret-32-bytes-minimum-len!!,k1=old-secret-32-bytes-minimum-len!!",
		})
		cfg := mustLoad(t)
		if cfg.JWTActiveKID != "k2" {
			t.Fatalf("JWTActiveKID = %q, want k2", cfg.JWTActiveKID)
		}
		if got := cfg.JWTKeys["k2"]; got != "new-secret-32-bytes-minimum-len!!" {
			t.Fatalf("JWTKeys[k2] = %q", got)
		}
		if got := cfg.JWTKeys["k1"]; got != "old-secret-32-bytes-minimum-len!!" {
			t.Fatalf("JWTKeys[k1] = %q", got)
		}
	})

	t.Run("malformed env k=v rejected on Load", func(t *testing.T) {
		t.Setenv("CONFIG_PATH", t.TempDir())
		setEnvs(t, map[string]string{
			"JWT_KEYS": "invalid-no-equals",
		})
		if _, err := Load(); err == nil {
			t.Fatal("expected error for malformed JWT_KEYS")
		}
	})
}

func TestLoad_JWTKeyRingReplacesLowerPriorityConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_PATH", dir)
	t.Setenv("APP_ENV", "development")
	writeYAML(t, dir, "base.yaml", "jwt:\n  secret: original-legacy-secret\n  active_kid: default\n  keys:\n    default: original-key\n")
	writeYAML(t, dir, "development.yaml", "jwt:\n  active_kid: KeyV2\n  keys:\n    KeyV2: second-key\n    keyv2: distinct-case-sensitive-key\n")
	writeYAML(t, dir, "local.yaml", "jwt:\n  refresh_ttl: 168h\n")

	cfg := mustLoad(t)
	if cfg.JWTActiveKID != "KeyV2" || len(cfg.JWTKeys) != 2 || cfg.JWTKeys["KeyV2"] != "second-key" || cfg.JWTKeys["keyv2"] != "distinct-case-sensitive-key" {
		t.Fatal("environment YAML must replace the base ring without changing kid case; omitted local ring must inherit it")
	}
	if cfg.JWTSecret != "original-legacy-secret" {
		t.Fatal("overriding jwt.keys must not overwrite jwt.secret")
	}
	if err := cfg.validateJWTConfig(); err != nil {
		t.Fatalf("valid case-sensitive key ring rejected: %v", err)
	}

	writeYAML(t, dir, "local.yaml", "jwt:\n  active_kid: ''\n  keys: {}\n")
	if cfg := mustLoad(t); cfg.JWTActiveKID != "" || len(cfg.JWTKeys) != 0 {
		t.Fatal("explicit empty YAML ring must clear all inherited keys")
	}

	t.Setenv("JWT_ACTIVE_KID", "KeyV3")
	t.Setenv("JWT_KEYS", "KeyV3=third-key")
	t.Setenv("JWT_SECRET", "")
	if cfg := mustLoad(t); cfg.JWTSecret != "" || cfg.JWTActiveKID != "KeyV3" || len(cfg.JWTKeys) != 1 || cfg.JWTKeys["KeyV3"] != "third-key" {
		t.Fatal("environment must override the YAML ring and clear the legacy secret")
	}

	writeYAML(t, dir, "local.yaml", "jwt:\n  active_kid: KeyV3\n  keys:\n    KeyV3: local-third-key\n")
	t.Setenv("JWT_ACTIVE_KID", "")
	t.Setenv("JWT_KEYS", "")
	if cfg := mustLoad(t); cfg.JWTActiveKID != "" || len(cfg.JWTKeys) != 0 {
		t.Fatal("explicit empty environment values must clear the YAML ring and active kid")
	}
}

func TestLoad_MalformedJWTKeysDoNotEchoInput(t *testing.T) {
	t.Setenv("CONFIG_PATH", t.TempDir())
	const key = "synthetic-key-material-only-for-redaction-test"
	for _, raw := range []string{"k1=first-key," + key, "k1=first-key,=" + key, "k1=first-key,k1=" + key} {
		t.Setenv("JWT_KEYS", raw)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "JWT_KEYS") || !strings.Contains(err.Error(), "第 2 项") {
			t.Fatal("expected a JWT_KEYS error identifying the second entry")
		}
		if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "first-key") {
			t.Fatal("startup error must not include JWT_KEYS material")
		}
	}
}

func writeYAML(t *testing.T, dir, filename, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", filename, err)
	}
}
