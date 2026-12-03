package mysql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestRetryOnDeadlock(t *testing.T) {
	deadlock := &mysql.MySQLError{Number: 1213, Message: "deadlock found"}

	t.Run("RetriesThenSucceeds", func(t *testing.T) {
		attempts := 0
		err := retryOnDeadlock(context.Background(), func() error {
			attempts++
			if attempts < adminTxMaxAttempts {
				return deadlock
			}
			return nil
		})
		if err != nil {
			t.Fatalf("retryOnDeadlock err = %v, want nil", err)
		}
		if attempts != adminTxMaxAttempts {
			t.Errorf("attempts = %d, want %d", attempts, adminTxMaxAttempts)
		}
	})

	t.Run("WrappedDeadlockIsRetried", func(t *testing.T) {
		attempts := 0
		err := retryOnDeadlock(context.Background(), func() error {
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
		err := retryOnDeadlock(context.Background(), func() error {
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

	t.Run("ExhaustsAttempts", func(t *testing.T) {
		attempts := 0
		err := retryOnDeadlock(context.Background(), func() error {
			attempts++
			return deadlock
		})
		var mysqlErr *mysql.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1213 {
			t.Fatalf("err = %v, want MySQL 1213", err)
		}
		if attempts != adminTxMaxAttempts {
			t.Errorf("attempts = %d, want %d", attempts, adminTxMaxAttempts)
		}
	})

	t.Run("RespectsContextCancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		attempts := 0
		err := retryOnDeadlock(ctx, func() error {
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
