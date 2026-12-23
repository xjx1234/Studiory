// Package metrics 提供 Prometheus 指标采集：HTTP 中间件、/metrics handler，
// 以及 database/sql 连接池 / Redis 的自定义 Collector。
//
// 设计要点：
//   - 使用独立的 *prometheus.Registry（不污染全局 DefaultRegisterer，便于测试）。
//   - HTTP label 使用路由模板（c.FullPath()）而非真实路径，避免 label 基数爆炸。
//   - QPS / P99 / 错误率由 Prometheus 端用 PromQL 从下列原始指标派生，应用只暴露原始量。
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metricsPath 是指标端点路径，中间件会跳过对它自身的统计。
const metricsPath = "/metrics"

// Metrics 持有注册表与 HTTP 相关指标。
type Metrics struct {
	registry *prometheus.Registry

	reqTotal    *prometheus.CounterVec
	reqDuration *prometheus.HistogramVec
	inFlight    prometheus.Gauge

	codeSendTotal *prometheus.CounterVec

	cleanupTotal *prometheus.CounterVec

	rateLimitFallbackTotal *prometheus.CounterVec

	auditWriteFailedTotal *prometheus.CounterVec

	refreshReplayTotal *prometheus.CounterVec

	revocationPending      prometheus.Gauge
	revocationDue          prometheus.Gauge
	revocationBatchSize    prometheus.Gauge
	revocationSnapshotTime prometheus.Gauge
	revocationReconcile    *prometheus.CounterVec
}

// New 创建 Metrics，注册 Go runtime / process 默认采集器与 HTTP 指标。
func New() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		registry: reg,
		reqTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "HTTP 请求总数（按方法、路由模板、状态码）。",
		}, []string{"method", "route", "status"}),
		reqDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP 请求耗时分布（秒）。",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route", "status"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "http_requests_in_flight",
			Help: "当前正在处理的 HTTP 请求数。",
		}),
		codeSendTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_code_send_total",
			Help: "验证码下发次数（按渠道与结果）。channel 取值：sms/email/unknown（请求体里的其它值统一归为 unknown）；outcome 取值：sent/cooldown/target_quota/ip_quota/unsupported_channel/invalid_request/storage_error/dispatch_error。",
		}, []string{"channel", "outcome"}),

		cleanupTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_code_cleanup_total",
			Help: "验证码下发失败后清理冷却/验证码键的次数（按渠道与结果）。result 取值：ok/error；error 非 0 表示用户会继续被冷却键挡住 60 秒，" +
				"且那 5 分钟内躺在 Redis 里的验证码对应的邮件其实没发出去。",
		}, []string{"channel", "result"}),

		rateLimitFallbackTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rate_limit_store_fallback_total",
			Help: "限流存储从 Redis 降级为进程内内存的次数（按限流域）。非 0 表示多副本部署下限流阈值会按副本数放大。",
		}, []string{"scope"}),

		auditWriteFailedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "admin_audit_write_failed_total",
			Help: "后台管理审计写入失败次数（按原因）。reason 取值：invalid_actor（操作者 ID 解析失败，审计被跳过）/ create_failed（审计入库失败）。非 0 表示存在「业务变更已生效但无审计记录」的操作，需按日志补录。",
		}, []string{"reason"}),

		refreshReplayTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_refresh_replay_total",
			Help: "Refresh Token 重放检测次数（按处置结果）。result 取值：revoked（已吊销该会话，refresh/access 立即失效）/ revoke_failed（吊销失败，会话可能在 TTL 内继续有效，需人工排查）/ no_session（token 无 sid 或未启用会话存储，仅拒绝本次刷新）。",
		}, []string{"result"}),

		revocationPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_revocation_pending",
			Help: "最近成功采样的共享 outbox 全部吊销任务数，包含退避中的任务。",
		}),
		revocationDue: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_revocation_due",
			Help: "共享 outbox 中到期的吊销任务数，不受批次上限影响。",
		}),
		revocationBatchSize: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_revocation_batch_size",
			Help: "本实例最近一次成功读取的补偿批次行数，默认最多 100。",
		}),
		revocationSnapshotTime: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_revocation_snapshot_timestamp_seconds",
			Help: "最近一次成功统计积压的轮次起点（Unix 秒），尚未成功时为 0。",
		}),
		revocationReconcile: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "session_revocation_reconcile_total",
			Help: "会话吊销补偿的单条任务处置结果。result 取值：revoked（成功）/ failed（吊销失败，已退避）/ clear_failed（吊销成功但 outbox 清理失败，已退避）。",
		}, []string{"result"}),
	}
	reg.MustRegister(m.reqTotal, m.reqDuration, m.inFlight, m.codeSendTotal, m.cleanupTotal, m.rateLimitFallbackTotal, m.auditWriteFailedTotal, m.refreshReplayTotal)
	reg.MustRegister(m.revocationPending, m.revocationDue, m.revocationBatchSize, m.revocationSnapshotTime, m.revocationReconcile)
	return m
}

// ObserveRateLimitFallback 记录一次限流存储降级（实现 middleware.RateLimitFallbackObserver）。
func (m *Metrics) ObserveRateLimitFallback(scope string) {
	m.rateLimitFallbackTotal.WithLabelValues(scope).Inc()
}

// ObserveCodeSend 记录一次验证码下发结果（实现 authservice.CodeSendObserver）。
func (m *Metrics) ObserveCodeSend(channel, outcome string) {
	m.codeSendTotal.WithLabelValues(channel, outcome).Inc()
}

// ObserveCodeCleanup 记录一次「下发失败后清理冷却/验证码键」的结果
// （实现 authservice.CodeSendObserver）。
func (m *Metrics) ObserveCodeCleanup(channel, result string) {
	m.cleanupTotal.WithLabelValues(channel, result).Inc()
}

// ObserveAuditWriteFailed 记录一次审计写入失败（实现 adminservice.AuditObserver）。
func (m *Metrics) ObserveAuditWriteFailed(reason string) {
	m.auditWriteFailedTotal.WithLabelValues(reason).Inc()
}

// ObserveRefreshReplay 记录一次 refresh token 重放处置（实现 authservice.RefreshReplayObserver）。
func (m *Metrics) ObserveRefreshReplay(result string) {
	m.refreshReplayTotal.WithLabelValues(result).Inc()
}

// ObserveRevocationBatchSize 仅表示 List 实际提取量，不等于本轮处理成功数。
func (m *Metrics) ObserveRevocationBatchSize(size int) {
	m.revocationBatchSize.Set(float64(size))
}

// ObserveRevocationBacklog 只接收成功的数据库快照；失败时保留上次读数和时间。
func (m *Metrics) ObserveRevocationBacklog(total, due int64, sampledAt time.Time) {
	m.revocationPending.Set(float64(total))
	m.revocationDue.Set(float64(due))
	m.revocationSnapshotTime.Set(float64(sampledAt.Unix()))
}

// ObserveRevocationReconcile 记录一条补偿任务的处置结果
// （实现 revocation.Observer）。
func (m *Metrics) ObserveRevocationReconcile(result string) {
	m.revocationReconcile.WithLabelValues(result).Inc()
}

// Registerer 返回底层注册表，供注册自定义 Collector（SQL 连接池 / Redis）。
func (m *Metrics) Registerer() prometheus.Registerer {
	return m.registry
}

// Handler 返回 /metrics 的 HTTP handler。
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Middleware 返回 Gin 中间件，统计请求数、耗时与在途请求。
// 跳过对 /metrics 自身的统计，避免噪声。
func (m *Metrics) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.Path == metricsPath {
			c.Next()
			return
		}

		start := time.Now()
		m.inFlight.Inc()

		c.Next()

		m.inFlight.Dec()

		// 用路由模板而非真实路径，避免高基数；未匹配路由统一归为 "unmatched"
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		status := strconv.Itoa(c.Writer.Status())
		method := normalizeMethod(c.Request.Method)

		m.reqTotal.WithLabelValues(method, route, status).Inc()
		m.reqDuration.WithLabelValues(method, route, status).Observe(time.Since(start).Seconds())
	}
}

// normalizeMethod 把请求方法收敛到有限集合。
//
// HTTP 方法是一个由客户端控制的 token（net/http 只要求它是合法 token），
// 攻击者可以持续发送自定义方法（如 `FOOBAR /x`）为 method label 制造
// 无限时间序列。只保留标准方法，其余统一记为 OTHER。
func normalizeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}
