// Package outbounderr 提供 OAuth 等出站 HTTP 调用的统一错误脱敏与安全分类。
//
// 设计原则：
//   - 出站请求的 *url.Error.URL 与底层错误原文都可能包含敏感信息
//     （如查询串里的 id_token/access_token、userinfo，或 3xx 不可解析的 Location 头原文）。
//   - 业务日志（internal/oauth -> service LogInternal）与可观测性追踪（internal/telemetry span）
//     必须共用本包的唯一分类与脱敏实现，绝不把未脱敏的底层 err.Error() 直接写入日志或 span。
package outbounderr

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// 固定白名单错误分类：只暴露有限枚举文本，不包含任何原始 URL 或上游响应片段。
const (
	CategoryCanceled    = "context_canceled"
	CategoryTimeout     = "timeout"
	CategoryRedirect    = "redirect_error"
	CategoryInvalidURL  = "invalid_url"
	CategoryDNS         = "dns_error"
	CategoryTLS         = "tls_error"
	CategoryConnRefused = "connection_refused"
	CategoryNetwork     = "network_error"
	CategoryEOF         = "unexpected_eof"
	CategoryUnknown     = "outbound_error"
)

// Result 表示统一脱敏与分类后的安全错误结果。
type Result struct {
	Err      error  // 脱敏后的 error（若原错含 *url.Error 则外层仍为 *url.Error）
	Category string // 固定白名单分类，可直接用于 span status / error.type
}

// SafeCause 用固定分类名替代原始底层错误文本，防止 Location/URL/上游文本泄漏；
// 仅对已知安全的上下文哨兵错误（context.Canceled / context.DeadlineExceeded）保留 Unwrap 语义。
type SafeCause struct {
	Category string
	sentinel error
}

func (e *SafeCause) Error() string {
	if e == nil || e.Category == "" {
		return CategoryUnknown
	}
	return e.Category
}

func (e *SafeCause) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.sentinel
}

// Classify 对出站请求错误执行统一脱敏与安全分类。
//
// 行为保证：
//  1. 剥离最外层 *url.Error 的 query / fragment / userinfo；URL 不可解析时替换为固定占位；
//  2. 完全丢弃任意底层错误原文（包含 stdlib `failed to parse Location header "..."`），
//     以固定白名单 Category 替代；
//  3. 若错误链属于 context.Canceled / context.DeadlineExceeded，保留 errors.Is 语义。
func Classify(err error) Result {
	if err == nil {
		return Result{}
	}

	var existing *SafeCause
	if errors.As(err, &existing) && existing != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr != nil {
			return Result{
				Err: &url.Error{
					Op:  sanitizeOp(urlErr.Op),
					URL: SanitizeURL(urlErr.URL),
					Err: &SafeCause{Category: existing.Category, sentinel: existing.sentinel},
				},
				Category: existing.Category,
			}
		}
		return Result{
			Err:      &SafeCause{Category: existing.Category, sentinel: existing.sentinel},
			Category: existing.Category,
		}
	}

	var urlErr *url.Error
	hasURLErr := errors.As(err, &urlErr) && urlErr != nil

	cause := unwrapURLErrors(err)
	op := ""
	if hasURLErr {
		op = sanitizeOp(urlErr.Op)
	}
	cat, sentinel := classifyCause(cause, op)
	safeCause := &SafeCause{Category: cat, sentinel: sentinel}

	if hasURLErr {
		return Result{
			Err: &url.Error{
				Op:  op,
				URL: SanitizeURL(urlErr.URL),
				Err: safeCause,
			},
			Category: cat,
		}
	}
	return Result{
		Err:      safeCause,
		Category: cat,
	}
}

// Sanitize 是 Classify(err).Err 的便捷包装。
func Sanitize(err error) error {
	return Classify(err).Err
}

// SanitizeURL 仅保留 scheme://host/path，彻底移除 userinfo、query、fragment；
// 解析失败（含控制字符/非法转义）或非 http(s) URL 直接返回固定占位，避免残余凭据泄漏。
func SanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "[redacted-url]"
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "[redacted-url]"
	}
	safe := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return safe.String()
}

func unwrapURLErrors(err error) error {
	cur := err
	for {
		var ue *url.Error
		if !errors.As(cur, &ue) || ue == nil || ue.Err == nil {
			return cur
		}
		cur = ue.Err
	}
}

func sanitizeOp(op string) string {
	switch strings.ToUpper(strings.TrimSpace(op)) {
	case http.MethodGet:
		return "Get"
	case http.MethodPost:
		return "Post"
	case http.MethodPut:
		return "Put"
	case http.MethodPatch:
		return "Patch"
	case http.MethodDelete:
		return "Delete"
	case http.MethodHead:
		return "Head"
	case "PARSE":
		return "parse"
	default:
		return "request"
	}
}

func classifyCause(err error, op string) (category string, sentinel error) {
	if err == nil {
		return CategoryUnknown, nil
	}
	if errors.Is(err, context.Canceled) {
		return CategoryCanceled, context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return CategoryTimeout, context.DeadlineExceeded
	}

	msg := err.Error()
	// stdlib client.go 在 3xx 解析 Location 失败或重定向超限时只用 fmt.Errorf 拼接文本，不保留结构化错误。
	if strings.Contains(msg, "Location header") || strings.Contains(msg, "stopped after ") || errors.Is(err, http.ErrUseLastResponse) {
		return CategoryRedirect, nil
	}

	var netErr net.Error
	if (errors.As(err, &netErr) && netErr.Timeout()) || os.IsTimeout(err) || strings.Contains(msg, "Client.Timeout exceeded") {
		return CategoryTimeout, nil
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return CategoryDNS, nil
	}

	if isTLSError(err) {
		return CategoryTLS, nil
	}

	if errors.Is(err, syscall.ECONNREFUSED) {
		return CategoryConnRefused, nil
	}

	var (
		opErr   *net.OpError
		addrErr *net.AddrError
	)
	if errors.As(err, &opErr) || errors.As(err, &addrErr) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) {
		return CategoryNetwork, nil
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return CategoryEOF, nil
	}

	var (
		escErr  url.EscapeError
		hostErr url.InvalidHostError
	)
	if errors.As(err, &escErr) || errors.As(err, &hostErr) || op == "parse" ||
		strings.Contains(msg, "invalid control character") ||
		strings.Contains(msg, "unsupported protocol scheme") {
		return CategoryInvalidURL, nil
	}

	return CategoryUnknown, nil
}

func isTLSError(err error) bool {
	var (
		tlsRecord tls.RecordHeaderError
		tlsVerify *tls.CertificateVerificationError
		x509Inv   x509.CertificateInvalidError
		x509Unk   x509.UnknownAuthorityError
		x509Host  x509.HostnameError
		x509Roots x509.SystemRootsError
	)
	return errors.As(err, &tlsRecord) ||
		errors.As(err, &tlsVerify) ||
		errors.As(err, &x509Inv) ||
		errors.As(err, &x509Unk) ||
		errors.As(err, &x509Host) ||
		errors.As(err, &x509Roots)
}
