//go:build integration && unix

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"
)

// 用 HTTP 100 Continue 确认真实 handler 已开始读 body。直到 SIGTERM 关闭监听后
// 才发送登录参数，保证 DB 查询和 Redis 会话写入发生在 Shutdown 等待期间。
func TestSIGTERMDrainsLogin(t *testing.T) {
	binary := buildCommand(t, ".")
	phone, password := uniquePhone(), "ShutdownTest123!"
	user := registerAndLogin(t, phone, password)
	result := drainRequest(t, binary, "/api/v1/auth/login", map[string]string{
		"grant_type": "password", "phone": phone, "password": password,
	}, 0)
	var login loginData
	if err := json.Unmarshal(result.Data, &login); err != nil || login.User.ID != user.User.ID || login.Tokens.AccessToken == "" {
		t.Fatalf("missing drained login result: %v", err)
	}
	w, profile := doJSON(t, http.MethodGet, "/api/v1/user/profile", nil, bearer(login.Tokens.AccessToken)...)
	if w.Code != http.StatusOK || profile.Code != 0 {
		t.Fatalf("new session not usable after exit: HTTP %d/%d", w.Code, profile.Code)
	}
}

// 模拟发码路由上的慢请求：停机后保持在途超过旧的 10s 窗口，再让 handler 继续。
// 使用 mock 验证码，不访问外部服务，仍须走实际 Redis 写入与 HTTP 响应。
func TestSIGTERMDrainsLongSendCode(t *testing.T) {
	drainRequest(t, buildCommand(t, "."), "/api/v1/auth/send-code", map[string]string{
		"type": "sms", "target": uniquePhone(),
	}, 11*time.Second)
}

func drainRequest(t *testing.T, binary, path string, payload map[string]string, hold time.Duration) apiResponse {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := testCommand(ctx, binary)
	cmd.Env = append(cmd.Env, "SERVER_ADDR="+addr)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() { exitErr = cmd.Wait(); close(exited) }()
	defer func() {
		cancel()
		<-exited
		if t.Failed() {
			t.Logf("API output: %s", logs.Bytes())
		}
	}()

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/ready", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-exited:
			t.Fatalf("API exited before ready: %v", exitErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	conn, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(hold + 12*time.Second)); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\nConnection: close\r\n\r\n", path, addr, len(body)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	interim, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = interim.Body.Close()
	if interim.StatusCode != http.StatusContinue {
		t.Fatalf("%s not in flight: %s", path, interim.Status)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		probe, err := net.DialTimeout("tcp4", addr, 250*time.Millisecond)
		if errors.Is(err, syscall.ECONNREFUSED) {
			break
		}
		// 关闭监听可能与探测握手重叠，产生短暂的 ECONNRESET。
		// 重置本身不能证明端口已关闭，仍须在原期限内等到 ECONNREFUSED。
		if err == nil {
			_ = probe.Close()
		} else if !errors.Is(err, syscall.ECONNRESET) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("API listener did not refuse connections after SIGTERM (last probe: %v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hold > 0 {
		select {
		case <-exited:
			t.Fatalf("API exited while %s was in flight: %v", path, exitErr)
		case <-time.After(hold):
		}
	}
	if _, err := conn.Write(body); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var result apiResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || result.Code != 0 {
		t.Fatalf("%s interrupted: HTTP %d/%d", path, resp.StatusCode, result.Code)
	}
	select {
	case <-exited:
		if exitErr != nil {
			t.Fatalf("unclean exit: %v", exitErr)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("API did not exit after draining the request")
	}
	if bytes.Contains(logs.Bytes(), []byte("shutdown failed")) || bytes.Contains(logs.Bytes(), []byte("did not stop in time")) {
		t.Fatal("shutdown used a timeout fallback")
	}
	return result
}
