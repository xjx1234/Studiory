package store

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type RedisOptions struct {
	PoolSize int
	// ReadTimeout / WriteTimeout 限制单次 Redis 往返，避免网络抖动拖住请求 goroutine。
	// 0 表示沿用 go-redis 默认值（3s）。
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// NewRedis 创建 Redis 客户端。
// 调用方需在程序退出时调用 client.Close()。
func NewRedis(ctx context.Context, redisURL string, opts RedisOptions, log *zap.Logger) (redis.UniversalClient, error) {
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	if opts.PoolSize > 0 {
		opt.PoolSize = opts.PoolSize
	}
	if opts.ReadTimeout > 0 {
		opt.ReadTimeout = opts.ReadTimeout
	}
	if opts.WriteTimeout > 0 {
		opt.WriteTimeout = opts.WriteTimeout
	}
	// 读写取调用方 deadline 与单次 I/O 超时的较早者，重试共享原始预算。
	// 否则 /ready 的 2s 预算会被单次 Redis 读超时（默认 3s）覆盖。
	opt.ContextTimeoutEnabled = true
	if opt.TLSConfig != nil {
		// go-redis v9.7.3 的默认 TLS 拨号不传 ctx。保留 URL 的 TLS 配置和
		// 客户端初始化后的拨号超时，让新连接的握手也遵守同一截止时间。
		opt.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := tls.Dialer{
				NetDialer: &net.Dialer{Timeout: opt.DialTimeout, KeepAlive: 5 * time.Minute},
				Config:    opt.TLSConfig,
			}
			return d.DialContext(ctx, network, addr)
		}
	}

	client := redis.NewClient(opt)

	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, err
	}

	if log != nil {
		log.Info("Redis 连接成功",
			zap.Int("pool_size", opt.PoolSize),
			zap.Duration("read_timeout", opt.ReadTimeout),
			zap.Duration("write_timeout", opt.WriteTimeout),
		)
	}

	return client, nil
}
