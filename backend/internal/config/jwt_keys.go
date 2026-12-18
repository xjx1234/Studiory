package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/viper"
)

// jwtKeyRingSetting 将密钥环视为一个不可拆分的配置值。否则 Viper 会把 kid 转成小写，
// 还会递归合并各层的密钥，导致被上层配置移除的密钥继续验签。
type jwtKeyRingSetting struct{ raw any }

func newYAMLViper() *viper.Viper {
	v := viper.NewWithOptions(viper.WithDecoderRegistry(jwtConfigDecoders{viper.NewCodecRegistry()}))
	v.SetConfigType("yaml")
	return v
}

type jwtConfigDecoders struct{ *viper.DefaultCodecRegistry }

func (r jwtConfigDecoders) Decoder(format string) (viper.Decoder, error) {
	d, err := r.DefaultCodecRegistry.Decoder(format)
	if err != nil {
		return nil, err
	}
	return jwtConfigDecoder{d}, nil
}

type jwtConfigDecoder struct{ viper.Decoder }

func (d jwtConfigDecoder) Decode(data []byte, values map[string]any) error {
	if err := d.Decoder.Decode(data, values); err != nil {
		return err
	}
	for name, raw := range values {
		if !strings.EqualFold(name, "jwt") {
			continue
		}
		settings, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		for key, ring := range settings {
			if strings.EqualFold(key, "keys") {
				settings[key] = jwtKeyRingSetting{raw: ring}
			}
		}
	}
	return nil
}

func parseJWTKeys(raw any) (map[string]string, error) {
	if setting, ok := raw.(jwtKeyRingSetting); ok {
		raw = setting.raw
	}
	switch value := raw.(type) {
	case nil:
		return nil, nil
	case string:
		return parseJWTKeyList(value)
	case map[string]any:
		keys := make(map[string]string, len(value))
		for kid, rawSecret := range value {
			secret, ok := rawSecret.(string)
			if !ok {
				return nil, errors.New("配置项 jwt.keys 的密钥必须是字符串")
			}
			keys[kid] = secret
		}
		return keys, nil
	default:
		return nil, errors.New("配置项 jwt.keys 必须是映射或 kid=secret 列表")
	}
}

func parseJWTKeyList(value string) (map[string]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	keys := make(map[string]string)
	for i, entry := range strings.Split(value, ",") {
		kid, secret, ok := strings.Cut(entry, "=")
		kid = strings.TrimSpace(kid)
		// 配置错误会直接出现在启动日志，不能回显条目（即使是缺少分隔符的条目）。
		if !ok || kid == "" || secret == "" {
			return nil, fmt.Errorf("配置项 jwt.keys (JWT_KEYS) 第 %d 项无效：应为非空的 kid=secret（逗号分隔）", i+1)
		}
		if _, dup := keys[kid]; dup {
			return nil, fmt.Errorf("配置项 jwt.keys (JWT_KEYS) 第 %d 项的 kid 重复", i+1)
		}
		keys[kid] = secret
	}
	return keys, nil
}
