// Package session 管理用户登录会话（多设备 / 单设备），基于 Redis。
//
// 多设备模式（multiDevice=true）：每次登录创建独立 session，互不影响；登出仅吊销当前 session。
// 单设备模式（multiDevice=false）：新登录覆盖旧 session，旧设备 token 立即失效。
//
// 有效期语义为「绝对过期」：session 在登录时写入 TTL，之后无论刷新多少次 token 都不再延长。
// 因此用户最长在线时间等于 sessionTTL（默认与 refresh token 一致，7 天），到期必须重新登录。
// 绝对过期避免「refresh token 每次续 7 天、session 却被悄悄拉长」导致会话无限续命；
// 若需要滑动过期，应在 Refresh 路径显式续期并同步更新本文件的键 TTL 与文档。
package session

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	baseservice "backend/internal/service"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// 单设备模式的读改写必须整段原子。
//
// 这三个脚本解决的是同一类并发缺陷：Register 原来是「RevokeAll → SET session → SET active」
// 三条独立命令，两个并发登录可以交错成
//
//	A: RevokeAll(无旧会话)  B: RevokeAll(无旧会话)  A: SET session:A
//	B: SET session:B        A: SET active:A         B: SET active:B
//
// 结果是 session:A 与 session:B 两个键都存在、且各自都通过 uid 校验——单设备模式下同时有两个
// 有效会话。go test -race 抓不到它（没有共享内存竞态，问题出在 Redis 命令之间的窗口）。
// 用 Lua 把「读活动指针 → 清理旧会话 → 写新会话 → 切指针」放进一次原子执行，
// 同时把「只有活动指针指向的 sid 才算有效」写进 Validate/CheckAccess，双保险：
// 即便将来有人把脚本改回多步，指针唯一性也能保证任一时刻最多一个 sid 通过校验。
const (
	// registerSingleLua 单设备登录：删掉旧活动会话 → 写新会话 → 切活动指针。
	// KEYS: 1=activeKey 2=新 sessionKey
	// ARGV: 1=session 键前缀 2=userID 3=TTL(ms) 4=新 sessionID
	// 旧 sessionKey 名由活动指针的值拼出（动态键）：本仓库只用单实例/主从 Redis，
	// 不支持 Cluster（CheckAccess 的 MGET 已跨 key 前缀，本就不兼容 Cluster）。
	registerSingleLua = `
local active = redis.call('GET', KEYS[1])
if active then
    redis.call('DEL', ARGV[1] .. active)
end
redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[3])
redis.call('SET', KEYS[1], ARGV[4], 'PX', ARGV[3])
return 1
`

	// revokeSingleLua 单设备登出：删会话键，并只在活动指针仍指向该 sid 时清指针，
	// 避免把并发新登录刚写进去的指针删掉（那会让新会话无故失效）。
	// KEYS: 1=activeKey  ARGV: 1=session 键前缀 2=sessionID
	revokeSingleLua = `
redis.call('DEL', ARGV[1] .. ARGV[2])
if redis.call('GET', KEYS[1]) == ARGV[2] then
    redis.call('DEL', KEYS[1])
end
return 1
`

	// revokeAllSingleLua 单设备全量吊销：读指针、删该会话、删指针，作为一个原子操作。
	// 分开执行时可能与并发登录交错，把「刚写入的新指针」删掉或漏删旧会话。
	// KEYS: 1=activeKey  ARGV: 1=session 键前缀
	revokeAllSingleLua = `
local active = redis.call('GET', KEYS[1])
if active then
    redis.call('DEL', ARGV[1] .. active)
end
redis.call('DEL', KEYS[1])
return 1
`

	// 多设备模式的「写会话 + 写索引」「读索引 + 删会话 + 删索引」同样必须原子。
	// 分步执行时存在一条不可恢复的路径：RevokeAll 先 SMEMBERS 拿到旧成员，
	// 此时并发登录写完 session 并 SADD 进索引，RevokeAll 再 DEL 整个索引——
	// 新会话的键还在、却已经不在索引里，后续 RevokeAll 永远看不到它（改密/禁用都吊销不掉）。
	// 索引是 RevokeAll 唯一的枚举来源，一旦漂移就没有兜底手段，所以只能靠原子性根治。

	// registerMultiLua 多设备登录：写会话键 + 入索引 + 续索引 TTL。
	// 集合只是 RevokeAll 的枚举索引，TTL 取「覆盖最新一次登录」即可；
	// 续期集合不会延长任何旧 session——Validate 只认 session:{sid} 自身的 TTL。
	// KEYS: 1=sessionKey 2=setKey  ARGV: 1=userID 2=sessionID 3=TTL(ms)
	registerMultiLua = `
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
redis.call('SADD', KEYS[2], ARGV[2])
redis.call('PEXPIRE', KEYS[2], ARGV[3])
return 1
`

	// revokeMultiLua 多设备登出：删会话键 + 移出索引。
	// KEYS: 1=sessionKey 2=setKey  ARGV: 1=sessionID
	revokeMultiLua = `
redis.call('DEL', KEYS[1])
redis.call('SREM', KEYS[2], ARGV[1])
return 1
`

	// revokeAllMultiLua 多设备全量吊销：读成员、删各会话键、删索引，一次原子完成。
	// 成员名拼会话键需要动态键（同上，本仓库不支持 Cluster）。
	// KEYS: 1=setKey  ARGV: 1=session 键前缀
	revokeAllMultiLua = `
local ids = redis.call('SMEMBERS', KEYS[1])
for i = 1, #ids do
    redis.call('DEL', ARGV[1] .. ids[i])
end
redis.call('DEL', KEYS[1])
return #ids
`

	// revokeBeforeMultiLua 多设备「按边界吊销」：只删创建时间不晚于边界的会话。
	// 成员读取、会话值解析、删除必须原子：补偿任务可能重试或多副本并发执行，
	// 无条件 RevokeAll 会把重试期间的新登录一起删掉。
	// 值是 `uid|createdMs`（见 sessionValue）；旧格式（纯 uid）按 created=0 处理，
	// 方向安全（一定落在边界之前 → 可吊销）。会话键已过期时顺手清掉索引成员。
	// KEYS: 1=setKey  ARGV: 1=session 键前缀 2=边界(Unix 毫秒)
	revokeBeforeMultiLua = `
local ids = redis.call('SMEMBERS', KEYS[1])
local revoked = 0
for i = 1, #ids do
    local key = ARGV[1] .. ids[i]
    local val = redis.call('GET', key)
    local created = 0
    if val then
        local sep = string.find(val, '|', 1, true)
        if sep then
            created = tonumber(string.sub(val, sep + 1)) or 0
        end
    end
    if created <= tonumber(ARGV[2]) then
        redis.call('DEL', key)
        redis.call('SREM', KEYS[1], ids[i])
        revoked = revoked + 1
    end
end
return revoked
`

	// revokeBeforeSingleLua 单设备「按边界吊销」：只在活动会话创建于边界之前时才删除。
	// 并发新登录会把指针换到新 sid，此时 created 晚于边界，指针与会话都保留。
	// KEYS: 1=activeKey  ARGV: 1=session 键前缀 2=边界(Unix 毫秒)
	revokeBeforeSingleLua = `
local active = redis.call('GET', KEYS[1])
if not active then
    return 0
end
local key = ARGV[1] .. active
local val = redis.call('GET', key)
local created = 0
if val then
    local sep = string.find(val, '|', 1, true)
    if sep then
        created = tonumber(string.sub(val, sep + 1)) or 0
    end
end
if created <= tonumber(ARGV[2]) then
    redis.call('DEL', key)
    redis.call('DEL', KEYS[1])
    return 1
end
return 0
`
)

// Store 是会话状态的 Redis 存储。
type Store struct {
	rdb         redis.UniversalClient
	prefix      string
	sessionTTL  time.Duration
	multiDevice bool
	failOpen    bool // Redis故障时：true=放行（可用性优先）；false=拒绝（安全性优先）
	// now 是会话创建时间的来源，默认 time.Now。
	// 存在的意义只有一个：让「创建时间」可被测试固定，从而确定性地构造
	// 「边界 .100、会话 .500」这类同秒场景（生产不替换）。
	now func() time.Time
}

// NewStore 创建会话存储。sessionTTL 是会话的绝对寿命（登录时写入，刷新不续期），
// 建议与 refresh token 有效期一致。
// failOpen 控制 Redis 故障时的降级策略：true=放行所有 session（可用性优先）；
// false=拒绝所有 session（安全性优先）。
func NewStore(rdb redis.UniversalClient, prefix string, multiDevice bool, sessionTTL time.Duration, failOpen bool) *Store {
	return &Store{
		rdb:         rdb,
		prefix:      prefix,
		sessionTTL:  sessionTTL,
		multiDevice: multiDevice,
		failOpen:    failOpen,
		now:         time.Now,
	}
}

// MultiDevice 返回当前是否为多设备模式。
func (s *Store) MultiDevice() bool {
	return s.multiDevice
}

// clock 返回会话创建时间；未注入时退回 time.Now（零值 Store 也安全）。
func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// NewSessionID 生成新的会话 ID。
func NewSessionID() string {
	return uuid.New().String()
}

// Register 注册新会话。两种模式都用单条 Lua 原子完成，避免与并发吊销交错后
// 留下「有效但不在索引/指针里」的会话（那类会话后续无法被吊销）。
func (s *Store) Register(ctx context.Context, userID, sessionID string) error {
	if s.rdb == nil || userID == "" || sessionID == "" {
		return nil
	}

	canonical := baseservice.CanonicalUserID(userID)
	sessionKey := s.sessionKey(sessionID)
	value := sessionValue(canonical, s.clock())

	if !s.multiDevice {
		// 单设备：清理旧会话 + 写新会话 + 切活动指针必须原子，否则并发登录会留下两个
		// 都能通过校验的 session（见 registerSingleLua 注释里的交错时序）。
		if err := s.rdb.Eval(ctx, registerSingleLua,
			[]string{s.activeSessionKey(canonical), sessionKey},
			s.sessionKeyPrefix(), value, s.sessionTTLms(), sessionID,
		).Err(); err != nil {
			return fmt.Errorf("register single-device session: %w", err)
		}
		return nil
	}

	// 多设备：写会话键与入索引必须原子（见 registerMultiLua 注释）。
	// 值同时携带创建时间：按边界吊销只删「边界之前创建的会话」（见 RevokeAllBefore）。
	if err := s.rdb.Eval(ctx, registerMultiLua,
		[]string{sessionKey, s.userSessionsKey(canonical)},
		value, sessionID, s.sessionTTLms(),
	).Err(); err != nil {
		return fmt.Errorf("register multi-device session: %w", err)
	}
	return nil
}

// Validate 校验会话是否仍有效。
//
// 判断依据（多设备）：session:{sid} 键存在，且 value 与当前 userID 一致。
// 单设备还要加上第三条：活动指针 active_session:uid 必须仍然指向该 sid。
// 指针是「同一时刻最多一个有效会话」的最终裁决者——即使历史数据里残留了别的
// session 键（并发交错、旧版本遗留），它也不会被放行。
//   - 绝对过期：键在登录时写入 TTL，刷新不会续期，过期后必然查不到；
//   - 吊销：Revoke/RevokeAll 删除 session 键；单设备模式下 Register 原子地删旧建新；
//   - sessions:uid 集合只用于 RevokeAll 枚举，不参与有效性判断，
//     避免「集合被续期 → 过期旧 sid 复活」这类隐式副作用。
//
// Redis 故障时按 failOpen 策略降级：
//   - failOpen=true：放行（可用性优先，session 校验暂时跳过）
//   - failOpen=false：拒绝（安全性优先，所有请求被视为未认证）
func (s *Store) Validate(ctx context.Context, userID, sessionID string) bool {
	if s.rdb == nil || userID == "" || sessionID == "" {
		return true
	}

	canonical := baseservice.CanonicalUserID(userID)
	keys := []string{s.sessionKey(sessionID)}
	if !s.multiDevice {
		keys = append(keys, s.activeSessionKey(canonical))
	}

	values, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		// Redis 连接故障：按配置策略降级
		return s.failOpen
	}

	raw, ok := values[0].(string)
	if !ok {
		return false
	}
	if owner, _ := parseSessionValue(raw); owner != canonical {
		return false
	}
	if !s.multiDevice {
		active, ok := values[1].(string)
		if !ok || active != sessionID {
			return false
		}
	}
	return true
}

// CheckAccess 在一次 Redis 往返（MGET）内同时完成 access token 吊销检查与 session 校验。
//
// 鉴权中间件每个请求都要做这两件事，分开查是两次 RTT（session 校验内部还有 SIsMember/GET）。
// 两个键同属一个 key_prefix，用 MGET 合并后最坏情况也只需一次往返。
// 单设备模式额外带上活动指针，语义与 Validate 一致：只有指针指向的 sid 才算有效。
//
// 吊销判定按「会话创建时间 <= revoke:uid 边界」进行（毫秒精度）：token 的 iat 只有秒级
// 精度，用它和毫秒边界比较会把边界同一秒内新登录签发的票一起拒掉（会话有效却拿不到鉴权）。
// 没有 sid 的历史 token 没有会话可查，退回 iat 比较（秒级截断，更保守）。
//
// 返回值：
//   - (true, nil)  token 可用；
//   - (false, nil) 被吊销或 session 无效；
//   - (false, err) Redis 不可用，调用方按 failOpen 策略降级并记录日志。
//
// issuedAt 为空（个别历史 token 没有 iat）时跳过吊销比较，只校验 session。
func (s *Store) CheckAccess(ctx context.Context, userID, sessionID string, issuedAt *time.Time) (bool, error) {
	if s.rdb == nil || userID == "" {
		return true, nil
	}

	canonical := baseservice.CanonicalUserID(userID)
	checkRevoke := issuedAt != nil
	checkSession := sessionID != ""
	// 单设备模式必须校验活动指针，否则并发登录遗留的旧 session 键仍会放行。
	checkActive := !s.multiDevice && checkSession

	keys := make([]string, 0, 3)
	if checkRevoke {
		keys = append(keys, s.revokeKey(canonical))
	}
	if checkSession {
		keys = append(keys, s.sessionKey(sessionID))
	}
	if checkActive {
		keys = append(keys, s.activeSessionKey(canonical))
	}
	if len(keys) == 0 {
		return true, nil
	}

	values, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return false, err
	}

	idx := 0
	var boundaryMs int64
	hasBoundary := false
	if checkRevoke {
		if raw := values[idx]; raw != nil {
			revokedAt, ok := parseRevokeAt(raw)
			if !ok {
				// 吊销键的值损坏：按已吊销处理，宁可多拒一次也不放过。
				return false, nil
			}
			boundaryMs, hasBoundary = revokedAt, true
		}
		idx++
	}

	var sessionCreatedMs int64
	if checkSession {
		raw, ok := values[idx].(string)
		if !ok {
			return false, nil
		}
		owner, created := parseSessionValue(raw)
		if owner != canonical {
			return false, nil
		}
		sessionCreatedMs = created
		idx++
	}

	if hasBoundary {
		// 新旧判定优先用「会话创建时间」而不是 token 的 iat：
		// iat 只有秒级精度，拿它和毫秒边界比较会把同一秒内变更之后的新登录一起拒掉
		// （Validate 通过、CheckAccess 却拒绝，用户必须换票）。会话创建时间与边界
		// 同为毫秒精度，且本次 MGET 已经读到了会话值，不增加往返。
		if checkSession {
			if sessionCreatedMs <= boundaryMs {
				return false, nil
			}
		} else if issuedAt.UnixMilli() <= boundaryMs {
			// 没有 sid 的历史 token 没有会话可查，退回 iat 比较（秒级截断，更保守）。
			return false, nil
		}
	}

	if checkActive {
		active, ok := values[idx].(string)
		if !ok || active != sessionID {
			return false, nil
		}
	}
	return true, nil
}

// parseRevokeAt 解析 revoke:uid 键里存的失效边界（Unix 毫秒）。
//
// 兼容早期版本写入的「秒」：小于 1e12 的值按秒处理并换算成毫秒，
// 否则升级瞬间已存在的吊销键会被理解成 1970 年，等于瞬间失效。
func parseRevokeAt(raw any) (int64, bool) {
	var s string
	switch v := raw.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return 0, false
	}
	ts, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	if ts > 0 && ts < 1e12 {
		ts *= 1000
	}
	return ts, true
}

// Revoke 吊销单个会话（登出当前设备）。
// 返回底层 Redis 操作中遇到的所有错误（errors.Join），调用方应记录日志：
// 吊销失败意味着该会话在 TTL 到期前可能仍被 Validate 判定为有效。
func (s *Store) Revoke(ctx context.Context, userID, sessionID string) error {
	if s.rdb == nil || userID == "" || sessionID == "" {
		return nil
	}

	var errs []error

	if s.multiDevice {
		// 删会话键与移出索引必须原子：分步执行时与 RevokeAll 交错，会让「索引里没有、
		// 会话键还在」的孤儿会话重新出现。
		if err := s.rdb.Eval(ctx, revokeMultiLua,
			[]string{s.sessionKey(sessionID), s.userSessionsKey(userID)},
			sessionID,
		).Err(); err != nil {
			errs = append(errs, fmt.Errorf("del session key: %w", err))
		}
	} else {
		// 删会话键 + 比较并删除活动指针必须原子（脚本内含两步）：
		// 分开执行时可能删掉并发新登录刚写入的指针，让新会话无故失效。
		if err := s.rdb.Eval(ctx, revokeSingleLua,
			[]string{s.activeSessionKey(userID)},
			s.sessionKeyPrefix(), sessionID,
		).Err(); err != nil {
			errs = append(errs, fmt.Errorf("del active session: %w", err))
		}
	}
	return errors.Join(errs...)
}

// RevokeAll 吊销用户全部会话（改密、禁用账号）。
// 返回底层 Redis 操作中遇到的所有错误（errors.Join）：这是安全相关的关键操作
// （改密/禁用账号后应立即失效旧会话），调用方必须记录日志，不能静默丢弃。
func (s *Store) RevokeAll(ctx context.Context, userID string) error {
	if s.rdb == nil || userID == "" {
		return nil
	}

	var errs []error

	if s.multiDevice {
		// 读成员、删各会话键、删索引必须一次原子完成：任何一步被并发注册插进来，
		// 都会留下「不在索引里却仍然有效」的会话，之后再也吊销不掉。
		if err := s.rdb.Eval(ctx, revokeAllMultiLua,
			[]string{s.userSessionsKey(userID)},
			s.sessionKeyPrefix(),
		).Err(); err != nil {
			errs = append(errs, fmt.Errorf("revoke all sessions: %w", err))
		}
	} else {
		// 单设备只有「指针 + 它指向的会话」两项，读取与删除必须原子，
		// 否则会与并发登录交错：要么漏删旧会话，要么删掉新写入的指针。
		if err := s.rdb.Eval(ctx, revokeAllSingleLua,
			[]string{s.activeSessionKey(userID)},
			s.sessionKeyPrefix(),
		).Err(); err != nil {
			errs = append(errs, fmt.Errorf("del active session: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (s *Store) sessionKey(sessionID string) string {
	return fmt.Sprintf("%s:session:%s", s.prefix, sessionID)
}

// RevokeAllBefore 吊销用户在 cutoff 时刻及之前创建的会话，保留之后创建的新会话。
//
// 为什么需要「边界」而不是全量吊销：补偿任务至少执行一次，可能因删除待办失败而重试，
// 也可能被多个副本同时执行。无条件 RevokeAll 会把重试期间用户重新登录产生的合法会话
// 一起踢掉（ADR 0006 修订）。调用方必须用同一个 cutoff 写 access token 的
// revoke:uid（毫秒），CheckAccess 会按会话创建时间的毫秒精度判定新旧，两侧边界一致。
//
// 整个判断与删除在单条 Lua 脚本内完成：并发登录写入的新会话不会被误删。
func (s *Store) RevokeAllBefore(ctx context.Context, userID string, cutoff time.Time) error {
	if s.rdb == nil || userID == "" {
		return nil
	}

	canonical := baseservice.CanonicalUserID(userID)
	cutoffMs := cutoff.UnixMilli()

	if s.multiDevice {
		if err := s.rdb.Eval(ctx, revokeBeforeMultiLua,
			[]string{s.userSessionsKey(canonical)},
			s.sessionKeyPrefix(), cutoffMs,
		).Err(); err != nil {
			return fmt.Errorf("revoke sessions before boundary: %w", err)
		}
		return nil
	}

	if err := s.rdb.Eval(ctx, revokeBeforeSingleLua,
		[]string{s.activeSessionKey(canonical)},
		s.sessionKeyPrefix(), cutoffMs,
	).Err(); err != nil {
		return fmt.Errorf("revoke active session before boundary: %w", err)
	}
	return nil
}

// sessionValue 把会话归属与创建时间编码进一个值：`uid|unixMilli`。
//
// 创建时间是「按固定边界吊销」的唯一依据：Redis 的 SET 索引不带时间，
// 不落这个时间戳就只能靠执行时刻 time.Now() 判断新旧，重试必然误伤新登录。
func sessionValue(userID string, createdAt time.Time) string {
	return userID + "|" + strconv.FormatInt(createdAt.UnixMilli(), 10)
}

// parseSessionValue 解析会话值，返回归属用户与创建时间（Unix 毫秒）。
// 兼容旧格式（纯 uid）：缺少时间戳时按 created=0 处理，即一定早于任何边界、
// 一定可被吊销——方向安全，不会让历史会话逃过吊销。
func parseSessionValue(raw string) (owner string, createdMs int64) {
	sep := strings.LastIndexByte(raw, '|')
	if sep < 0 {
		return raw, 0
	}
	ms, err := strconv.ParseInt(raw[sep+1:], 10, 64)
	if err != nil {
		return raw, 0
	}
	return raw[:sep], ms
}

// sessionKeyPrefix 供 Lua 脚本用活动指针的值拼出旧会话键名（脚本内无法调用 Go 的键构造）。
func (s *Store) sessionKeyPrefix() string {
	return s.prefix + ":session:"
}

// sessionTTLms 把会话绝对寿命转成毫秒：Lua 的 SET ... PX 只接受整数毫秒。
func (s *Store) sessionTTLms() int64 {
	return int64(s.sessionTTL / time.Millisecond)
}

// revokeKey 与 admin/user service 写入吊销时间戳时使用的键名保持一致。
// uid 必须传 canonical 形式：历史 token 的 claim 可能是大写/带花括号的形式。
func (s *Store) revokeKey(canonicalUID string) string {
	return fmt.Sprintf("%s:revoke:uid:%s", s.prefix, canonicalUID)
}

func (s *Store) userSessionsKey(userID string) string {
	return fmt.Sprintf("%s:sessions:uid:%s", s.prefix, baseservice.CanonicalUserID(userID))
}

func (s *Store) activeSessionKey(userID string) string {
	return fmt.Sprintf("%s:active_session:uid:%s", s.prefix, baseservice.CanonicalUserID(userID))
}
