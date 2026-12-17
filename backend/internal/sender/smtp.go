package sender

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	pkgi18n "backend/pkg/i18n"
)

const (
	defaultSMTPDialTimeout = 5 * time.Second
	defaultSMTPSendTimeout = 10 * time.Second
)

// SMTPProvider 通过 SMTP 发送邮件验证码，是一个可直接使用的真实参考实现。
//
// 与 net/smtp.SendMail 相比，这里显式控制三件事，避免一次慢/黑洞 SMTP 连接把
// /api/v1/auth/send-code 的 goroutine 长期挂住：
//   - 建连超时（DialContext + dialTimeout）；
//   - 全流程 deadline（sendTimeout，且被 ctx 的更早 deadline 收敛）；
//   - ctx 取消立即中断阻塞中的读写（context.AfterFunc 把连接 deadline 设为当前时刻）。
//
// 配置了凭据（username 非空）时强制要求 STARTTLS：net/smtp 在服务端未声明 STARTTLS
// 时会明文提交认证信息，那等于把邮箱密码交给链路上的任何人。
type SMTPProvider struct {
	host string // 用于 EHLO 与 TLS ServerName
	addr string // host:port
	auth smtp.Auth
	from string

	dialTimeout time.Duration
	sendTimeout time.Duration
}

// NewSMTPProvider 构造 SMTP 邮件 Provider。username 为空时不做鉴权（适合内网中继）。
// 超时缺省用包内常量，可由 opts 覆写（配置项 smtp.dial_timeout / smtp.send_timeout）。
func NewSMTPProvider(host string, port int, username, password, from string, opts ...SMTPOption) *SMTPProvider {
	var auth smtp.Auth
	if username != "" {
		auth = smtp.PlainAuth("", username, password, host)
	}
	p := &SMTPProvider{
		host:        host,
		addr:        net.JoinHostPort(host, strconv.Itoa(port)),
		auth:        auth,
		from:        from,
		dialTimeout: defaultSMTPDialTimeout,
		sendTimeout: defaultSMTPSendTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// SMTPOption 按需覆写 SMTP Provider 的行为。用可选参数而非追加位置参数，
// 是为了让既有 5 参数构造调用（含测试）保持不变。
type SMTPOption func(*SMTPProvider)

// WithSMTPTimeouts 覆写建连与全流程超时。非正数沿用默认值：配置校验已拒绝 0，
// 这里只兜底直接调用构造器的使用方，避免一个漏配把 SMTP 变成「连上就超时」。
func WithSMTPTimeouts(dialTimeout, sendTimeout time.Duration) SMTPOption {
	return func(p *SMTPProvider) {
		if dialTimeout > 0 {
			p.dialTimeout = dialTimeout
		}
		if sendTimeout > 0 {
			p.sendTimeout = sendTimeout
		}
	}
}

func (p *SMTPProvider) Name() string { return "smtp" }

func (p *SMTPProvider) Supports(ch Channel) bool { return ch == ChannelEmail }

func (p *SMTPProvider) Send(ctx context.Context, msg Message) error {
	// 剥离 \r\n 防止 SMTP 头注入（防御纵深，上游已做格式校验）
	target := sanitizeHeader(msg.Target)
	return p.deliver(ctx, target, p.buildMessage(target, msg))
}

// buildMessage 组装一条 RFC 5322 邮件。
//
//   - Subject 用 RFC 2047 的 Q 编码（mime.QEncoding）包裹非 ASCII 文本：裸 UTF-8
//     标题不符合 RFC 5322，部分服务器会拒收或按本地编码乱码；
//   - 声明 MIME-Version / Content-Type，并声明正文用 quoted-printable，
//     避免长行超限与 8bit 传输问题；
//   - 正文按 msg.Locale 渲染（模板在 locales 中），不再写死中文。
func (p *SMTPProvider) buildMessage(target string, msg Message) []byte {
	subject := pkgi18n.LocalizeText(msg.Locale, "email_code_subject", nil, "验证码")
	text := pkgi18n.LocalizeText(msg.Locale, "email_code_body",
		map[string]any{"Code": msg.Code}, "您的验证码是 "+msg.Code+"，5 分钟内有效。")

	var buf bytes.Buffer
	// From 来自服务端配置（风险极低），但同样剥掉 CR/LF：一个误配的换行
	// 就足以注入额外邮件头。
	fmt.Fprintf(&buf, "From: %s\r\n", sanitizeHeader(p.from))
	fmt.Fprintf(&buf, "To: %s\r\n", target)
	fmt.Fprintf(&buf, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	buf.WriteString("\r\n")

	qp := quotedprintable.NewWriter(&buf)
	// 正文以换行结尾：RFC 5322 要求最后一行有行结束符，QP writer 会统一转成 CRLF。
	_, _ = qp.Write([]byte(text + "\n"))
	_ = qp.Close()
	return buf.Bytes()
}

func (p *SMTPProvider) deliver(ctx context.Context, to string, body []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("smtp send canceled: %w", err)
	}

	dialer := &net.Dialer{Timeout: p.dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", p.addr, err)
	}
	defer func() { _ = conn.Close() }()

	// ctx 取消时立刻把连接 deadline 拉到当前时刻，让阻塞中的 SMTP 读写返回错误，
	// 而不是等 sendTimeout 到点。AfterFunc 返回的 stop 必须在退出前调用。
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stop()

	deadline := time.Now().Add(p.sendTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("smtp set deadline: %w", err)
	}

	client, err := smtp.NewClient(conn, p.host)
	if err != nil {
		return fmt.Errorf("smtp handshake: %w", err)
	}
	defer func() { _ = client.Close() }()

	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{
			ServerName: p.host,
			MinVersion: tls.VersionTLS12,
		}); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	} else if p.auth != nil {
		return errors.New("smtp: server does not advertise STARTTLS; refusing to send credentials in plaintext")
	}

	if p.auth != nil {
		if err := client.Auth(p.auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := client.Mail(p.from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt to: %w", err)
	}
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := writer.Write(body); err != nil {
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("smtp close body: %w", err)
	}
	return client.Quit()
}

// sanitizeHeader 剥离字符串中的 CR/LF，防止注入额外邮件头。
func sanitizeHeader(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}
