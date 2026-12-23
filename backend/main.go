package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"backend/internal/app"
	"backend/internal/buildinfo"
	"backend/internal/config"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "配置错误: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "配置错误: %v\n", err)
		os.Exit(1)
	}

	logger := initLogger(cfg)
	defer func() { _ = logger.Sync() }()

	logger.Info("配置加载完成",
		zap.String("env", cfg.AppEnv),
		zap.String("addr", cfg.ServerAddr),
		zap.String("version", buildinfo.Version),
		zap.String("commit", buildinfo.Commit),
		zap.String("build_time", buildinfo.BuildTime),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a, err := app.New(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("应用初始化失败", zap.Error(err))
	}

	logger.Info("API 服务启动", zap.String("addr", cfg.ServerAddr))

	// 非阻塞启动 HTTP Server；启动失败通过 channel 通知主 goroutine，
	// 避免在 goroutine 内直接 Fatal（os.Exit 会跳过 defer 清理）
	serverErr := make(chan error, 1)
	go func() {
		if err := a.Server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// 等待退出信号（Ctrl+C 或 SIGTERM）或 Server 异常退出
	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("收到退出信号，开始优雅停机")
	case runErr = <-serverErr:
		logger.Error("服务器异常退出", zap.Error(runErr))
	}

	// 配置校验保证普通/发码请求预算都不超过 write_timeout。保留原有 10s 下限。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), max(10*time.Second, cfg.ServerWriteTimeout))
	shutdownErr := a.Shutdown(shutdownCtx)
	cancel()
	if shutdownErr != nil {
		logger.Error("服务未能优雅退出", zap.Error(shutdownErr))
	}

	// 清理完成后再以非零码退出（os.Exit 跳过 defer，故显式刷日志）
	if runErr != nil || shutdownErr != nil {
		_ = logger.Sync()
		os.Exit(1)
	}
	logger.Info("服务已安全退出")
}

// initLogger 根据配置初始化 Zap Logger。
func initLogger(cfg *config.Config) *zap.Logger {
	var (
		logger *zap.Logger
		err    error
	)

	level := zap.NewAtomicLevel()
	if err := level.UnmarshalText([]byte(strings.ToLower(cfg.LogLevel))); err != nil {
		level.SetLevel(zap.InfoLevel)
	}

	switch cfg.LogFormat {
	case "json":
		zapCfg := zap.NewProductionConfig()
		zapCfg.Level = level
		zapCfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
		logger, err = zapCfg.Build()
	default:
		zapCfg := zap.NewDevelopmentConfig()
		zapCfg.Level = level
		logger, err = zapCfg.Build()
	}

	if err != nil {
		panic("初始化 zap logger 失败: " + err.Error())
	}

	return logger
}
