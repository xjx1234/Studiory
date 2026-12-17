package sender

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"strings"
	"testing"
	"time"
)

// startFakeSMTP 启动一个最小 SMTP 服务端：可控制是否声明 STARTTLS、是否只接受连接不响应。
func startFakeSMTP(t *testing.T, advertiseSTARTTLS, silent bool) (string, int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()

		if silent {
			// 只接受连接、永不响应：模拟黑洞 SMTP，用于验证超时/取消能打断阻塞读。
			_, _ = bufio.NewReader(conn).ReadString('\n')
			return
		}

		fmt.Fprint(conn, "220 fake ESMTP\r\n")
		reader := bufio.NewReader(conn)
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				if advertiseSTARTTLS {
					fmt.Fprint(conn, "250-fake\r\n250-STARTTLS\r\n250 HELP\r\n")
				} else {
					fmt.Fprint(conn, "250-fake\r\n250 HELP\r\n")
				}
			case strings.HasPrefix(cmd, "DATA"):
				fmt.Fprint(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
				for {
					dataLine, dataErr := reader.ReadString('\n')
					if dataErr != nil {
						return
					}
					if strings.TrimRight(dataLine, "\r\n") == "." {
						break
					}
				}
				fmt.Fprint(conn, "250 OK\r\n")
			case strings.HasPrefix(cmd, "QUIT"):
				fmt.Fprint(conn, "221 bye\r\n")
				return
			default:
				fmt.Fprint(conn, "250 OK\r\n")
			}
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

// TestSMTPProvider_BuildMessageHeaders 固定邮件头契约：标题必须按 RFC 2047 编码，
// 并声明 MIME 版本 / Content-Type / 传输编码。裸 UTF-8 标题不符合 RFC 5322，
// 部分服务器会拒收或按本地编码显示成乱码。
func TestSMTPProvider_BuildMessageHeaders(t *testing.T) {
	p := NewSMTPProvider("smtp.example.com", 25, "", "", "no-reply@example.com")
	raw := string(p.buildMessage("a@b.c", Message{Channel: ChannelEmail, Target: "a@b.c", Code: "123456"}))

	if strings.Contains(raw, "Subject: 验证码") {
		t.Error("Subject 仍然直接写入裸 UTF-8，未按 RFC 2047 编码")
	}
	if !strings.Contains(raw, "Subject: =?utf-8?") {
		t.Errorf("Subject 缺少 RFC 2047 编码: %q", raw)
	}
	for _, header := range []string{
		"MIME-Version: 1.0\r\n",
		"Content-Type: text/plain; charset=UTF-8\r\n",
		"Content-Transfer-Encoding: quoted-printable\r\n",
	} {
		if !strings.Contains(raw, header) {
			t.Errorf("缺少邮件头 %q", strings.TrimSpace(header))
		}
	}

	if body := decodedBody(t, raw); !strings.Contains(body, "123456") {
		t.Errorf("正文缺少验证码: %q", body)
	}
}

// TestSMTPProvider_RendersBodyByLocale 验证正文随请求语言切换，不再写死中文。
func TestSMTPProvider_RendersBodyByLocale(t *testing.T) {
	p := NewSMTPProvider("smtp.example.com", 25, "", "", "no-reply@example.com")

	zh := string(p.buildMessage("a@b.c", Message{Channel: ChannelEmail, Target: "a@b.c", Code: "111111"}))
	enRaw := string(p.buildMessage("a@b.c", Message{
		Channel: ChannelEmail, Target: "a@b.c", Code: "654321", Locale: "en",
	}))
	// 纯 ASCII 标题不需要编码，保持可读即可。
	if !strings.Contains(enRaw, "Subject: Verification code\r\n") {
		t.Errorf("英文标题未生效: %q", enRaw)
	}
	en := decodedBody(t, enRaw)
	if !strings.Contains(en, "654321") || !strings.Contains(en, "expires") {
		t.Errorf("英文正文未生效: %q", en)
	}
	if zhBody := decodedBody(t, zh); !strings.Contains(zhBody, "验证码") {
		t.Errorf("默认（中文）正文未生效: %q", zhBody)
	}
}

// decodedBody 取出 quoted-printable 编码后的正文并解码。
func decodedBody(t *testing.T, raw string) string {
	t.Helper()

	sep := strings.Index(raw, "\r\n\r\n")
	if sep < 0 {
		t.Fatalf("邮件缺少头/正文分隔: %q", raw)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(raw[sep+4:])))
	if err != nil {
		t.Fatalf("decode quoted-printable body: %v", err)
	}
	return string(decoded)
}

// TestSMTPProvider_RequiresSTARTTLSForAuth 固定「配置了凭据就不允许明文提交」这条契约。
func TestSMTPProvider_RequiresSTARTTLSForAuth(t *testing.T) {
	host, port := startFakeSMTP(t, false, false)
	p := NewSMTPProvider(host, port, "user", "secret", "no-reply@example.com")

	err := p.Send(context.Background(), Message{Channel: ChannelEmail, Target: "a@b.c", Code: "123456"})
	if err == nil {
		t.Fatal("expected error when server does not advertise STARTTLS and credentials are configured")
	}
	if !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("error should mention STARTTLS, got %v", err)
	}
}

// TestSMTPProvider_NoAuthAllowsPlaintextRelay 验证无凭据的内网中继仍可用（没有密码可泄漏）。
func TestSMTPProvider_NoAuthAllowsPlaintextRelay(t *testing.T) {
	host, port := startFakeSMTP(t, false, false)
	// 服务端未实现 MAIL/RCPT/DATA 的完整流程，但会回 250，足以证明客户端不会在
	// 「未声明 STARTTLS」这一步就拒绝无凭据连接。
	p := NewSMTPProvider(host, port, "", "", "no-reply@example.com")
	p.sendTimeout = 2 * time.Second

	if err := p.Send(context.Background(), Message{Channel: ChannelEmail, Target: "a@b.c", Code: "123456"}); err != nil {
		t.Fatalf("unauthenticated relay should not require STARTTLS, got %v", err)
	}
}

// TestSMTPProvider_ContextCancellationInterruptsBlockingIO 验证 ctx 到期能立刻打断黑洞连接。
func TestSMTPProvider_ContextCancellationInterruptsBlockingIO(t *testing.T) {
	host, port := startFakeSMTP(t, false, true)
	p := NewSMTPProvider(host, port, "", "", "no-reply@example.com")
	p.sendTimeout = 30 * time.Second // 远大于 ctx 超时，确保打断来自 ctx 而不是 sendTimeout

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := p.Send(ctx, Message{Channel: ChannelEmail, Target: "a@b.c", Code: "123456"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error for black-holed SMTP server")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("send blocked for %s; ctx cancellation did not interrupt I/O", elapsed)
	}
}

// TestSMTPProvider_WithSMTPTimeoutsAppliesToConnection 配置项必须真的落到连接层：
// 黑洞 SMTP 下把 send_timeout 收到 50ms，就应在 50ms 附近失败，
// 而不是按包内默认的 10s 干等（这条用例专门盯「smtp.send_timeout 写了但没接线」）。
func TestSMTPProvider_WithSMTPTimeoutsAppliesToConnection(t *testing.T) {
	host, port := startFakeSMTP(t, false, true)
	p := NewSMTPProvider(host, port, "", "", "no-reply@example.com",
		WithSMTPTimeouts(time.Second, 50*time.Millisecond))

	start := time.Now()
	err := p.Send(context.Background(), Message{Channel: ChannelEmail, Target: "a@b.c", Code: "123456"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("黑洞 SMTP 应在 send_timeout 到点后失败")
	}
	if elapsed > 2*time.Second {
		t.Errorf("耗时 %s，说明 smtp.send_timeout 没下发到连接（仍在用默认 %s）", elapsed, defaultSMTPSendTimeout)
	}
}

// TestSMTPProvider_WithSMTPTimeoutsIgnoresNonPositive 非正数沿用包内默认：
// 一个漏配的 0 会把 SMTP 变成「一连上就超时」，宁可退回已知默认值。
func TestSMTPProvider_WithSMTPTimeoutsIgnoresNonPositive(t *testing.T) {
	p := NewSMTPProvider("smtp.example.com", 25, "", "", "no-reply@example.com",
		WithSMTPTimeouts(0, -time.Second))

	if p.dialTimeout != defaultSMTPDialTimeout {
		t.Errorf("dialTimeout = %s, want %s", p.dialTimeout, defaultSMTPDialTimeout)
	}
	if p.sendTimeout != defaultSMTPSendTimeout {
		t.Errorf("sendTimeout = %s, want %s", p.sendTimeout, defaultSMTPSendTimeout)
	}
}
