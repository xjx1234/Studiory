package validator

import (
	"net/url"
	"regexp"
	"strings"

	"backend/pkg/strutil"

	ut "github.com/go-playground/universal-translator"
	"github.com/go-playground/validator/v10"
)

var (
	reChinaPhone   = regexp.MustCompile(`^1[3-9]\d{9}$`)
	rePasswordSafe = regexp.MustCompile(`[a-zA-Z]`) // 至少含一个字母
	rePasswordNum  = regexp.MustCompile(`[0-9]`)    // 至少含一个数字
)

// maxPasswordBytes 是 bcrypt 能处理的密码字节上限，超过会返回 ErrPasswordTooLong。
const maxPasswordBytes = 72

// registerCustomRules 注册项目特有的校验规则。
// 新增规则时按同样模式扩展即可。
func registerCustomRules(v *validator.Validate, zhTrans, enTrans ut.Translator) {
	registerPhoneCN(v, zhTrans, enTrans)
	registerPassword(v, zhTrans, enTrans)
	registerAvatarURL(v, zhTrans, enTrans)
}

// phone_cn 校验中国大陆手机号（1[3-9]xxxxxxxxx）。
//
// 先归一化再匹配：允许 "+86 138-0013-8000"、"(138) 0013 8000" 这类书写形式，
// 与 send-code 的 target 判定口径一致。请求体本身不做改写，service 层仍会
// 调 strutil.NormalizePhone，落库/查库使用的都是裸 11 位。
func registerPhoneCN(v *validator.Validate, zhTrans, enTrans ut.Translator) {
	_ = v.RegisterValidation("phone_cn", func(fl validator.FieldLevel) bool {
		return reChinaPhone.MatchString(strutil.NormalizePhone(fl.Field().String()))
	})

	_ = v.RegisterTranslation("phone_cn", zhTrans,
		func(ut ut.Translator) error {
			return ut.Add("phone_cn", "{0} 必须是有效的中国大陆手机号", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("phone_cn", fe.Field())
			return t
		},
	)

	_ = v.RegisterTranslation("phone_cn", enTrans,
		func(ut ut.Translator) error {
			return ut.Add("phone_cn", "{0} must be a valid China mobile number", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("phone_cn", fe.Field())
			return t
		},
	)
}

// IsStrongPassword 是 HTTP strong_password 和管理员 Seed 共用的密码规则：
// 8–72 字节，至少含一个英文字母和一个数字。无需初始化 Gin 校验器。
//
// 上限 72 来自 bcrypt：x/crypto/bcrypt 对超过 72 字节的密码直接返回
// ErrPasswordTooLong，若不在此拦截，注册/改密会变成 500。这里按字节计数
// （len 而非 utf8.RuneCountInString），与 bcrypt 的实际限制保持一致。
func IsStrongPassword(s string) bool {
	return len(s) >= 8 && len(s) <= maxPasswordBytes && rePasswordSafe.MatchString(s) && rePasswordNum.MatchString(s)
}

func registerPassword(v *validator.Validate, zhTrans, enTrans ut.Translator) {
	_ = v.RegisterValidation("strong_password", func(fl validator.FieldLevel) bool {
		return IsStrongPassword(fl.Field().String())
	})

	_ = v.RegisterTranslation("strong_password", zhTrans,
		func(ut ut.Translator) error {
			return ut.Add("strong_password", "{0} 需为 8-72 字节，且包含字母和数字", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("strong_password", fe.Field())
			return t
		},
	)

	_ = v.RegisterTranslation("strong_password", enTrans,
		func(ut ut.Translator) error {
			return ut.Add("strong_password", "{0} must be 8-72 bytes and contain both letters and numbers", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("strong_password", fe.Field())
			return t
		},
	)
}

// IsValidAvatarURL 校验用户头像地址：允许空串（PATCH 显式清空头像）或带主机名的绝对 https URL。
// 拒绝 javascript:/data:/http:/相对路径等输入，避免存储危险 scheme 或无效链接。
func IsValidAvatarURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && u.Host != "" && u.Hostname() != ""
}

// avatar_url 校验头像 URL：空串允许（用于清空），非空时必须是带主机名的绝对 https URL。
func registerAvatarURL(v *validator.Validate, zhTrans, enTrans ut.Translator) {
	_ = v.RegisterValidation("avatar_url", func(fl validator.FieldLevel) bool {
		return IsValidAvatarURL(fl.Field().String())
	})

	_ = v.RegisterTranslation("avatar_url", zhTrans,
		func(ut ut.Translator) error {
			return ut.Add("avatar_url", "{0} 必须是有效的 https URL", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("avatar_url", fe.Field())
			return t
		},
	)

	_ = v.RegisterTranslation("avatar_url", enTrans,
		func(ut ut.Translator) error {
			return ut.Add("avatar_url", "{0} must be a valid https URL", true)
		},
		func(ut ut.Translator, fe validator.FieldError) string {
			t, _ := ut.T("avatar_url", fe.Field())
			return t
		},
	)
}
