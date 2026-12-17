package authservice

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"backend/internal/sender"
	baseservice "backend/internal/service"
	"backend/internal/service/domainerr"
	pkgi18n "backend/pkg/i18n"
	"backend/pkg/strutil"

	"go.uber.org/zap"
)

const (
	codeExpiry       = 5 * time.Minute
	codeSendCooldown = 60 * time.Second
	// codeQuotaWindow 是下发配额的统计窗口（滚动窗口，从首次下发开始计时）。
	codeQuotaWindow = 24 * time.Hour

	// codeCleanupTimeout 是「下发失败后清理冷却/验证码键」的独立预算：Redis 卡住时
	// 也不能把 handler 无限挂住。慢 SMTP 走到清理这一步时请求 ctx 已经过期，
	// 沿用请求 ctx 的 Del 会被 go-redis 立刻拒绝，等于没有回滚。
	codeCleanupTimeout = 2 * time.Second

	cleanupResultOK    = "ok"
	cleanupResultError = "error"

	// storeCodeLua 原子写入验证码并重置尝试计数：新码与旧计数必须同生共死，
	// 否则旧码累计的失败次数会让新码第一次输错就被判超限。
	// KEYS: 1=验证码键 2=尝试计数键；ARGV: 1=验证码 2=TTL(ms)
	storeCodeLua = `
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('DEL', KEYS[2])
return 1
`

	// verifyCodeLua 原子校验验证码：匹配则删除验证码与尝试计数并返回 1；
	// key 不存在返回 -1；不匹配时累加尝试次数，达到上限（ARGV[2]）则作废验证码并返回 -2。
	// KEYS: 1=验证码键 2=尝试计数键
	// ARGV: 1=请求提交的验证码 2=最大尝试次数（<=0 关闭）3=计数 TTL(ms)
	verifyCodeLua = `
local val = redis.call('GET', KEYS[1])
if not val then
    return -1
end
if val == ARGV[1] then
    redis.call('DEL', KEYS[1])
    redis.call('DEL', KEYS[2])
    return 1
end
local max = tonumber(ARGV[2])
if max and max > 0 then
    local attempts = redis.call('INCR', KEYS[2])
    if attempts == 1 then
        redis.call('PEXPIRE', KEYS[2], ARGV[3])
    end
    if attempts >= max then
        redis.call('DEL', KEYS[1])
        return -2
    end
end
return 0
`

	// sendCodeQuotaLua 原子完成「目标配额 → IP 配额 → 冷却 → 计数」四步，避免并发请求
	// 同时通过检查导致配额被击穿，也避免先占冷却再因配额拒绝而白占 60 秒。
	// KEYS: 1=目标配额键 2=IP 配额键 3=冷却键
	// ARGV: 1=目标上限 2=IP 上限 3=配额窗口(ms) 4=冷却窗口(ms)；上限 < 0 表示跳过该维度
	// 返回: >=1 成功；-1 目标配额用尽；-2 IP 配额用尽；-3 冷却中
	sendCodeQuotaLua = `
local targetLimit = tonumber(ARGV[1])
if targetLimit >= 0 then
    local used = tonumber(redis.call('GET', KEYS[1]) or '0')
    if used >= targetLimit then
        return -1
    end
end
local ipLimit = tonumber(ARGV[2])
if ipLimit >= 0 then
    local used = tonumber(redis.call('GET', KEYS[2]) or '0')
    if used >= ipLimit then
        return -2
    end
end
if not redis.call('SET', KEYS[3], '1', 'NX', 'PX', ARGV[4]) then
    return -3
end
if targetLimit >= 0 then
    local n = redis.call('INCR', KEYS[1])
    if n == 1 then
        redis.call('PEXPIRE', KEYS[1], ARGV[3])
    end
end
if ipLimit >= 0 then
    local n = redis.call('INCR', KEYS[2])
    if n == 1 then
        redis.call('PEXPIRE', KEYS[2], ARGV[3])
    end
end
return 1
`
)

// 下发结果标签（指标 auth_code_send_total 的 outcome 维度，必须是有限集合）。
const (
	codeOutcomeSent               = "sent"
	codeOutcomeCooldown           = "cooldown"
	codeOutcomeTargetQuota        = "target_quota"
	codeOutcomeIPQuota            = "ip_quota"
	codeOutcomeUnsupportedChannel = "unsupported_channel"
	codeOutcomeInvalidRequest     = "invalid_request"
	codeOutcomeStorageError       = "storage_error"
	codeOutcomeDispatchError      = "dispatch_error"
)

// errCacheUnavailable 表示没有注入缓存实现：属于装配/部署错误，不是用户输入的问题。
var errCacheUnavailable = errors.New("auth: cache store is nil")

// SendCode 生成验证码、写入 Redis，并通过下发器（多服务商路由）发送。
//
// 流程：目标/IP 日配额 → 冷却限频 → 生成验证码 → 写 Redis → 经 codeSender 下发。
// 配额与冷却在同一个 Lua 脚本里原子判定；下发失败时清除冷却与验证码，允许用户立即重试
// （配额已计入，避免用「失败重试」绕过上限）。
func (s *AuthServiceImpl) SendCode(ctx context.Context, codeType, target, clientIP string) error {
	codeType = strings.ToLower(strings.TrimSpace(codeType))
	target = strings.TrimSpace(target)
	if codeType == "" || target == "" {
		s.observeCodeSend(codeType, codeOutcomeInvalidRequest)
		return domainerr.New(domainerr.CodeInvalidArgument, "code type and target are required")
	}
	// 渠道校验先于归一化：未知渠道的目标未必是号码/邮箱，若先按手机号清洗，
	// "x" 会变成空串，把本应记为 unsupported_channel 的请求误记成 invalid_request。
	if !s.codeChannelAllowed(codeType) {
		s.observeCodeSend(codeType, codeOutcomeUnsupportedChannel)
		return domainerr.New(domainerr.CodeChannelUnavailable, "code channel not enabled")
	}
	// 归一化后再判空：已知渠道里清洗后为空，说明目标不是有效号码/邮箱。
	// 键、下发、计数必须共用同一个标识形式。
	target = canonicalTarget(codeType, target)
	if target == "" {
		s.observeCodeSend(codeType, codeOutcomeInvalidRequest)
		return domainerr.New(domainerr.CodeInvalidArgument, "target invalid after normalization")
	}

	targetLimit := int64(s.codeDailyLimitPerTarget)
	if targetLimit <= 0 {
		targetLimit = -1 // 关闭该维度
	}
	ipLimit := int64(s.codeDailyLimitPerIP)
	if ipLimit <= 0 || clientIP == "" {
		ipLimit = -1
	}

	if s.cache == nil {
		// 没有缓存实现就无法做配额、冷却与验证码落库；按基础设施故障返回 500 并留日志，
		// 而不是像 brute_force 那样静默降级（那里降级只影响限速强度，这里会直接丢失验证码）。
		s.observeCodeSend(codeType, codeOutcomeStorageError)
		s.LogInternal(ctx, "SendCode cache unavailable", errCacheUnavailable,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return domainerr.Wrap(domainerr.CodeInternal, "send code: cache unavailable", errCacheUnavailable)
	}

	result, err := s.cache.Eval(ctx, sendCodeQuotaLua,
		[]string{
			s.codeQuotaKey(codeType, target),
			s.codeIPQuotaKey(clientIP),
			s.codeCooldownKey(codeType, target),
		},
		targetLimit, ipLimit,
		int64(codeQuotaWindow/time.Millisecond),
		int64(codeSendCooldown/time.Millisecond),
	)
	if err != nil {
		s.observeCodeSend(codeType, codeOutcomeStorageError)
		s.LogInternal(ctx, "SendCode quota check", err,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return domainerr.Wrap(domainerr.CodeInternal, "send code: quota check", err)
	}

	switch result {
	case int64(-1):
		s.observeCodeSend(codeType, codeOutcomeTargetQuota)
		return domainerr.New(domainerr.CodeTooManyRequests, "daily quota exhausted for target")
	case int64(-2):
		s.observeCodeSend(codeType, codeOutcomeIPQuota)
		return domainerr.New(domainerr.CodeTooManyRequests, "daily quota exhausted for ip")
	case int64(-3):
		s.observeCodeSend(codeType, codeOutcomeCooldown)
		return domainerr.New(domainerr.CodeTooManyRequests, "send cooldown active")
	}

	cooldownKey := s.codeCooldownKey(codeType, target)
	code, codeErr := s.generateCode(ctx)
	if codeErr != nil {
		s.observeCodeSend(codeType, codeOutcomeStorageError)
		s.rollbackCodeKeys(ctx, codeType, target, "generate-code", cooldownKey)
		return codeErr
	}

	key := s.codeRedisKey(codeType, target)
	attemptKey := s.codeAttemptKey(codeType, target)
	if _, err := s.cache.Eval(ctx, storeCodeLua, []string{key, attemptKey},
		code, int64(codeExpiry/time.Millisecond)); err != nil {
		s.observeCodeSend(codeType, codeOutcomeStorageError)
		s.LogInternal(ctx, "SendCode set code", err,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		s.rollbackCodeKeys(ctx, codeType, target, "store-code", cooldownKey)
		return domainerr.Wrap(domainerr.CodeInternal, "send code: store code", err)
	}

	if s.codeSender != nil {
		if err := s.codeSender.Send(ctx, sender.Message{
			Channel: sender.Channel(codeType),
			Target:  target,
			Code:    code,
			// 邮件正文按请求语言渲染（短信 Provider 忽略该字段）。
			Locale: pkgi18n.LocaleFromContext(ctx),
		}); err != nil {
			s.observeCodeSend(codeType, codeOutcomeDispatchError)
			s.LogInternal(ctx, "SendCode dispatch", err,
				zap.String("code_type", codeType),
				baseservice.TargetField(target),
			)
			// 下发失败：回滚冷却、验证码与尝试计数，便于用户重试
			s.rollbackCodeKeys(ctx, codeType, target, "dispatch", cooldownKey, key, attemptKey)
			return domainerr.Wrap(domainerr.CodeInternal, "send code: dispatch", err)
		}
	}

	s.observeCodeSend(codeType, codeOutcomeSent)
	return nil
}

// rollbackCodeKeys 清掉冷却/验证码键，让用户能立刻重试。
//
// 清理不能沿用请求 ctx：走到这一步多半是慢 SMTP 把请求预算耗光了，ctx 已取消，
// go-redis 会立刻返回 ctx 错误而根本不发起 DEL。原来 `_ = s.cache.Del(ctx, ...)`
// 把那个错误吞掉，于是「回滚」在超时路径上从未生效：冷却键继续挡用户 60 秒、
// 验证码键再躺 5 分钟，而配额已经在下发前扣掉了。
// WithoutCancel 只摘掉取消信号、保留 ctx 里的请求字段；2 秒独立预算防止 Redis 卡住
// 把 handler 无限挂住。清理结果一定要出指标和日志——它是用户「明明没收到 yet 被限流」的线索。
func (s *AuthServiceImpl) rollbackCodeKeys(ctx context.Context, codeType, target, reason string, keys ...string) {
	if len(keys) == 0 {
		return
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codeCleanupTimeout)
	defer cancel()

	if err := s.cache.Del(cleanupCtx, keys...); err != nil {
		s.observeCodeCleanup(codeType, cleanupResultError)
		s.LogInternal(ctx, "SendCode rollback "+reason, err,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return
	}
	s.observeCodeCleanup(codeType, cleanupResultOK)
}

func (s *AuthServiceImpl) observeCodeSend(channel, outcome string) {
	if s.codeObserver != nil {
		s.codeObserver.ObserveCodeSend(codeChannelLabel(channel), outcome)
	}
}

func (s *AuthServiceImpl) observeCodeCleanup(channel, result string) {
	if s.codeObserver != nil {
		s.codeObserver.ObserveCodeCleanup(codeChannelLabel(channel), result)
	}
}

// codeChannelLabel 把渠道标签收敛到有限集合。
// codeType 来自请求体，在渠道校验之前就可能被记录（invalid_request / unsupported_channel），
// 直接当标签会引入基数无上限的指标；与 HTTP method 归一化同理。
func codeChannelLabel(channel string) string {
	switch channel {
	case string(sender.ChannelSMS), string(sender.ChannelEmail):
		return channel
	default:
		return "unknown"
	}
}

func (s *AuthServiceImpl) codeChannelAllowed(codeType string) bool {
	if s.codeChannels == nil {
		return true // 未注入白名单（测试/兼容），保持旧行为
	}
	_, ok := s.codeChannels[codeType]
	return ok
}

// generateCode 生成验证码。
// 开发模式（allowMockCodeFallback）下返回固定的 MockVerificationCode 便于联调；
// 否则生成 6 位随机数字验证码。crypto/rand 失败时返回错误，不回退固定码。
func (s *AuthServiceImpl) generateCode(ctx context.Context) (string, error) {
	if s.allowMockCodeFallback {
		return MockVerificationCode, nil
	}
	const digits = "0123456789"
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(digits))))
		if err != nil {
			// crypto/rand 失败极罕见，但必须拒绝生成而非回退固定码
			s.LogInternal(ctx, "generateCode rand", err)
			return "", domainerr.Wrap(domainerr.CodeInternal, "generate code", err)
		}
		b[i] = digits[n.Int64()]
	}
	return string(b), nil
}

// verifyCode 校验验证码。
// 策略：先查 Redis，key 不存在时在开发阶段允许 MockVerificationCode 通过（便于本地无 Redis 调试）。
// 验证成功后删除 key，确保一次有效。
//
// 返回值区分三种情况：(true, nil) 通过；(false, nil) 验证码错误；
// (false, ErrInternal) 缓存缺失/Redis 故障——后者是基础设施问题，不能伪装成 401/400，
// 否则一次 Redis 抖动会表现为「所有人的验证码都错了」，且监控上看不到任何异常。
func (s *AuthServiceImpl) verifyCode(ctx context.Context, codeType, target, code string) (bool, error) {
	if s.cache == nil {
		s.LogInternal(ctx, "verifyCode cache unavailable", errCacheUnavailable,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return false, domainerr.Wrap(domainerr.CodeInternal, "verify code: cache unavailable", errCacheUnavailable)
	}
	key := s.codeRedisKey(codeType, target)
	attemptKey := s.codeAttemptKey(codeType, target)
	result, err := s.cache.Eval(ctx, verifyCodeLua, []string{key, attemptKey},
		code, int64(s.codeMaxAttempts), int64(codeExpiry/time.Millisecond))
	if err != nil {
		s.LogInternal(ctx, "verifyCode redis eval", err,
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return false, domainerr.Wrap(domainerr.CodeInternal, "verify code: redis eval", err)
	}

	count, ok := result.(int64)
	if !ok {
		s.LogInternal(ctx, "verifyCode unexpected lua result",
			fmt.Errorf("lua 返回值类型 %T，期望 int64", result),
			zap.String("code_type", codeType),
			baseservice.TargetField(target),
		)
		return false, domainerr.New(domainerr.CodeInternal, "verify code: unexpected lua result type")
	}

	switch count {
	case 1:
		return true, nil
	case -1:
		return s.allowMockCodeFallback && code == MockVerificationCode, nil
	case -2:
		// 超过单码尝试上限：验证码已作废。对外仍是「验证码错误」，不额外泄露状态；
		// 重新下发会重置尝试计数（见 SendCode）。
		return false, nil
	default:
		return false, nil
	}
}

func (s *AuthServiceImpl) codeRedisKey(codeType, target string) string {
	return fmt.Sprintf("%s:%s:%s", s.codePrefix, codeType, canonicalTarget(codeType, target))
}

func (s *AuthServiceImpl) codeCooldownKey(codeType, target string) string {
	return fmt.Sprintf("%s:%s:cooldown:%s", s.codePrefix, codeType, canonicalTarget(codeType, target))
}

// codeAttemptKey 是「单个验证码」的错误尝试计数器：下发新码时重置，
// 校验成功或达到上限时清理；TTL 与验证码一致，不会长期占用内存。
func (s *AuthServiceImpl) codeAttemptKey(codeType, target string) string {
	return fmt.Sprintf("%s:%s:attempt:%s", s.codePrefix, codeType, canonicalTarget(codeType, target))
}

// codeQuotaKey 是「按目标」的 24 小时下发计数器。
func (s *AuthServiceImpl) codeQuotaKey(codeType, target string) string {
	return fmt.Sprintf("%s:%s:quota:%s", s.codePrefix, codeType, canonicalTarget(codeType, target))
}

// codeIPQuotaKey 是「按 IP」的 24 小时下发计数器，所有渠道共用（防止换渠道绕过）。
func (s *AuthServiceImpl) codeIPQuotaKey(clientIP string) string {
	return fmt.Sprintf("%s:code:quota:ip:%s", s.codePrefix, clientIP)
}

// canonicalTarget 把手机号/邮箱收敛成唯一标识形式，是所有验证码键与账号查找的必经之路。
//
// 不归一化时 "Alice@x.com" 与 "alice@x.com"、"13800138000" 与 "8613800138000" 会落到
// 不同的冷却/配额桶：同一部手机能被连发几十条短信而每桶都「没超上限」，
// 同一个邮箱还能注册出两个账号（PG 的 UNIQUE 区分大小写，MySQL 的 unicode_ci 却不区分）。
// 键构造点自身做归一化，新增调用方就无法绕过这条规则。
func canonicalTarget(codeType, target string) string {
	target = strings.TrimSpace(target)
	if codeType == string(sender.ChannelEmail) {
		return strutil.NormalizeEmail(target)
	}
	return strutil.NormalizePhone(target)
}
