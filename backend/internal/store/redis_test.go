package store

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
)

func TestRedisDeadlineOnReusedConnection(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb, err := NewRedis(t.Context(), "redis://"+mr.Addr(), RedisOptions{ReadTimeout: 3 * time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool { return cmd == "PING" })
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := rdb.Ping(ctx).Err(); err == nil || time.Since(start) > time.Second {
		t.Fatalf("silent PING took %s, err=%v; want failure before Redis read timeout", time.Since(start), err)
	}
	mr.Server().SetPreHook(nil)
	if err := rdb.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("PING after recovery: %v", err)
	}
}

func TestRedisDeadlineDuringConnectionSetup(t *testing.T) {
	for _, scheme := range []string{"redis", "rediss"} {
		t.Run(scheme, func(t *testing.T) {
			// TCP 可连但不响应初始 HELLO 或 TLS 握手。
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err = NewRedis(ctx, scheme+"://"+ln.Addr().String(), RedisOptions{}, nil)
			if err == nil || time.Since(start) > time.Second {
				t.Fatalf("silent %s setup took %s, err=%v; want caller deadline", scheme, time.Since(start), err)
			}
		})
	}
}
