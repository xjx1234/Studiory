package store

import (
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
)

func TestApplyMySQLStatementTimeout(t *testing.T) {
	parse := func(t *testing.T, dsn string) *drivermysql.Config {
		t.Helper()
		cfg, err := drivermysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		return cfg
	}

	tests := []struct {
		name         string
		timeout      time.Duration
		wantMaxExec  string
		wantLockWait string
	}{
		{name: "seconds", timeout: 3 * time.Second, wantMaxExec: "3000", wantLockWait: "3"},
		{name: "sub-second rounds lock wait up", timeout: 250 * time.Millisecond, wantMaxExec: "250", wantLockWait: "1"},
		{name: "fractional seconds round up", timeout: 1500 * time.Millisecond, wantMaxExec: "1500", wantLockWait: "2"},
		{name: "sub-millisecond clamps to 1ms", timeout: 300 * time.Microsecond, wantMaxExec: "1", wantLockWait: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := parse(t, "user:pass@tcp(localhost:3306)/db?parseTime=true")
			applyMySQLStatementTimeout(cfg, tt.timeout)
			if got := cfg.Params["max_execution_time"]; got != tt.wantMaxExec {
				t.Fatalf("max_execution_time = %q, want %q", got, tt.wantMaxExec)
			}
			if got := cfg.Params["innodb_lock_wait_timeout"]; got != tt.wantLockWait {
				t.Fatalf("innodb_lock_wait_timeout = %q, want %q", got, tt.wantLockWait)
			}
			if !cfg.ParseTime {
				t.Fatal("existing dsn options must be preserved")
			}
		})
	}

	t.Run("non-positive disables", func(t *testing.T) {
		for _, timeout := range []time.Duration{0, -time.Second} {
			cfg := parse(t, "user:pass@tcp(localhost:3306)/db")
			applyMySQLStatementTimeout(cfg, timeout)
			if _, ok := cfg.Params["max_execution_time"]; ok {
				t.Fatalf("timeout %v must not set max_execution_time: %v", timeout, cfg.Params)
			}
			if _, ok := cfg.Params["innodb_lock_wait_timeout"]; ok {
				t.Fatalf("timeout %v must not set innodb_lock_wait_timeout: %v", timeout, cfg.Params)
			}
		}
	})

	t.Run("preserves existing params", func(t *testing.T) {
		cfg := parse(t, "user:pass@tcp(localhost:3306)/db?sql_mode=%27ANSI_QUOTES%27")
		applyMySQLStatementTimeout(cfg, 3*time.Second)
		if got := cfg.Params["sql_mode"]; got != "'ANSI_QUOTES'" {
			t.Fatalf("sql_mode = %q, want preserved", got)
		}
	})
}
