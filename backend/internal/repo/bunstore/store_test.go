package bunstore

import "testing"

func TestStoreOwnership(t *testing.T) {
	if !New(nil, Postgres()).ownsDB {
		t.Fatal("New should own the bun database handle")
	}
	if NewBorrowed(nil, Postgres()).ownsDB {
		t.Fatal("NewBorrowed must not own the bun database handle")
	}
}

// 传 nil 方言属于装配错误：构造函数必须立刻 panic，
// 不能让错误映射在运行期静默降级（见 Dialect 接口注释）。
func TestNilDialectPanics(t *testing.T) {
	t.Run("New", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("New with nil Dialect must panic")
			}
		}()
		New(nil, nil)
	})
	t.Run("NewBorrowed", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("NewBorrowed with nil Dialect must panic")
			}
		}()
		NewBorrowed(nil, nil)
	})
}
