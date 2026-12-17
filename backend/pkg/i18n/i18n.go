// Package i18n 封装 go-i18n/v2 的初始化与辅助函数，
// 供 middleware 和 resp 包共用，避免循环依赖。
package i18n

import (
	"context"
	"strings"

	"backend/locales"

	"github.com/BurntSushi/toml"
	"github.com/gin-gonic/gin"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"
)

// LocalizerKey 是注入到 Gin Context 中的 Key。
const LocalizerKey = "i18n:localizer"

// bundle 是全局翻译包，在 init 时初始化，进程内只初始化一次。
var bundle *i18n.Bundle

func init() {
	bundle = i18n.NewBundle(language.Chinese)
	bundle.RegisterUnmarshalFunc("toml", toml.Unmarshal)

	// 从 embed.FS 加载语言文件（文件名决定语言标签）
	mustLoad("active.zh.toml")
	mustLoad("active.en.toml")
}

func mustLoad(filename string) {
	if _, err := bundle.LoadMessageFileFS(locales.FS, filename); err != nil {
		panic("i18n: failed to load locale file " + filename + ": " + err.Error())
	}
}

// NewLocalizer 根据语言偏好字符串（Accept-Language 或 lang query param）创建 Localizer。
// 若未匹配到支持的语言则退回到简体中文。
func NewLocalizer(langs ...string) *i18n.Localizer {
	return i18n.NewLocalizer(bundle, append(langs, language.Chinese.String())...)
}

// GetLocalizer 从 Gin Context 取出 Localizer；若不存在则返回默认中文 Localizer。
func GetLocalizer(c *gin.Context) *i18n.Localizer {
	if v, exists := c.Get(LocalizerKey); exists {
		if l, ok := v.(*i18n.Localizer); ok {
			return l
		}
	}
	return NewLocalizer()
}

// Localize 翻译指定消息 ID，翻译失败时直接返回 msgID（保证不 panic）。
func Localize(c *gin.Context, msgID string) string {
	l := GetLocalizer(c)
	msg, err := l.Localize(&i18n.LocalizeConfig{MessageID: msgID})
	if err != nil {
		return msgID
	}
	return msg
}

// LocalizeWithData 支持模板变量的翻译，如 "Hello, {{.Name}}"。
func LocalizeWithData(c *gin.Context, msgID string, data map[string]any) string {
	l := GetLocalizer(c)
	msg, err := l.Localize(&i18n.LocalizeConfig{
		MessageID:    msgID,
		TemplateData: data,
	})
	if err != nil {
		return msgID
	}
	return msg
}

// supportedMatcher 是随二进制发布的消息语言集合。
var supportedMatcher = language.NewMatcher([]language.Tag{language.Chinese, language.English})

// NormalizeLocale 把 ?lang= 或 Accept-Language 收敛为受支持的语言标签（zh / en）。
//
// 输入可能是完整的 Accept-Language（"zh-CN,zh;q=0.9,en;q=0.8"），
// 这里按逗号/分号拆出候选标签再匹配；无法匹配时回退中文，
// 与错误消息的默认语言保持一致。
func NormalizeLocale(preferred ...string) string {
	tags := make([]string, 0, len(preferred))
	for _, raw := range preferred {
		for _, part := range strings.Split(raw, ",") {
			base, _, _ := strings.Cut(part, ";")
			if base = strings.TrimSpace(base); base != "" {
				tags = append(tags, base)
			}
		}
	}
	if len(tags) == 0 {
		return language.Chinese.String()
	}
	tag, _ := language.MatchStrings(supportedMatcher, tags...)
	// 只保留主语言子标签：MatchStrings 会附上 -u-rg 之类的区域扩展，
	// 而消息文件与邮件模板只按 zh / en 区分。
	base, _ := tag.Base()
	return base.String()
}

// LocalizeText 按语言标签翻译消息 ID（支持模板变量）；消息缺失或翻译失败时返回 fallback。
//
// 面向非 HTTP 场景（如邮件正文）：调用方拿不到 gin.Context，只持有收敛后的语言标签。
func LocalizeText(locale, msgID string, data map[string]any, fallback string) string {
	l := NewLocalizer(NormalizeLocale(locale))
	msg, err := l.Localize(&i18n.LocalizeConfig{
		MessageID:    msgID,
		TemplateData: data,
	})
	if err != nil || msg == "" {
		return fallback
	}
	return msg
}

// localeCtxKey 是请求语言标签在 context 中的私有 key。
type localeCtxKey struct{}

// WithLocale 把语言标签写入 context，供 service 层与基础设施（邮件模板）读取。
func WithLocale(ctx context.Context, locale string) context.Context {
	return context.WithValue(ctx, localeCtxKey{}, locale)
}

// LocaleFromContext 读取 context 中的语言标签；缺失时返回中文。
func LocaleFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(localeCtxKey{}).(string); ok && v != "" {
		return v
	}
	return language.Chinese.String()
}
