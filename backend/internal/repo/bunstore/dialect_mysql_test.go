package bunstore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestMySQLDialect(t *testing.T) {
	d := MySQL()

	if got := d.updatedAtExpr(); got != "CURRENT_TIMESTAMP(6)" {
		t.Fatalf("updatedAtExpr = %q", got)
	}
	if got := d.likeOp(); got != "LIKE" {
		t.Fatalf("likeOp = %q", got)
	}
	if got := d.likeEscapeClause(); got != ` ESCAPE '\\'` {
		t.Fatalf("likeEscapeClause = %q", got)
	}
	if got := d.ciEqCond("email"); got != "email = ?" {
		t.Fatalf("ciEqCond = %q", got)
	}

	if !d.uniqueViolation(&mysql.MySQLError{Number: 1062}) {
		t.Fatal("1062 must be a unique violation")
	}
	if d.uniqueViolation(&mysql.MySQLError{Number: 1213}) {
		t.Fatal("1213 must not be a unique violation")
	}
	if d.uniqueViolation(errors.New("boom")) {
		t.Fatal("generic errors must not be a unique violation")
	}
}

func TestRetryDeadlock(t *testing.T) {
	deadlock := &mysql.MySQLError{Number: 1213, Message: "deadlock found"}

	t.Run("RetriesThenSucceeds", func(t *testing.T) {
		attempts := 0
		err := retryDeadlock(context.Background(), func() error {
			attempts++
			if attempts < mysqlTxMaxAttempts {
				return deadlock
			}
			return nil
		})
		if err != nil {
			t.Fatalf("retryDeadlock err = %v, want nil", err)
		}
		if attempts != mysqlTxMaxAttempts {
			t.Errorf("attempts = %d, want %d", attempts, mysqlTxMaxAttempts)
		}
	})

	t.Run("WrappedDeadlockIsRetried", func(t *testing.T) {
		attempts := 0
		err := retryDeadlock(context.Background(), func() error {
			attempts++
			if attempts == 1 {
				return fmt.Errorf("update user: %w", deadlock)
			}
			return nil
		})
		if err != nil || attempts != 2 {
			t.Errorf("err = %v, attempts = %d; want nil/2", err, attempts)
		}
	})

	t.Run("StopsOnNonDeadlock", func(t *testing.T) {
		sentinel := errors.New("boom")
		attempts := 0
		err := retryDeadlock(context.Background(), func() error {
			attempts++
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want sentinel", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
	})

	t.Run("DoesNotRetryLockWaitTimeout", func(t *testing.T) {
		lockWait := &mysql.MySQLError{Number: 1205, Message: "lock wait timeout exceeded"}
		attempts := 0
		err := retryDeadlock(context.Background(), func() error {
			attempts++
			return lockWait
		})
		var mysqlErr *mysql.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1205 {
			t.Fatalf("err = %v, want MySQL 1205 passthrough", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1 (1205 must not be retried)", attempts)
		}
	})

	t.Run("ExhaustsAttempts", func(t *testing.T) {
		attempts := 0
		err := retryDeadlock(context.Background(), func() error {
			attempts++
			return deadlock
		})
		var mysqlErr *mysql.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1213 {
			t.Fatalf("err = %v, want MySQL 1213", err)
		}
		if attempts != mysqlTxMaxAttempts {
			t.Errorf("attempts = %d, want %d", attempts, mysqlTxMaxAttempts)
		}
	})

	t.Run("RespectsContextCancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		attempts := 0
		err := retryDeadlock(ctx, func() error {
			attempts++
			return deadlock
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
	})
}
