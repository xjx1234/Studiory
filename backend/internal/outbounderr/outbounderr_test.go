package outbounderr

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

func TestClassify_StripsCredentialsAndUnparseableLocation(t *testing.T) {
	const (
		secretToken    = "fake-credential-token-abc"
		secretLocation = "https://evil.example/cb?id_token=fake-credential-token-abc&bad=%"
	)

	cases := []struct {
		name         string
		err          error
		wantCat      string
		wantSentinel error
		wantURL      string
	}{
		{
			name: "redirect unparseable location error drops raw location text",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: errors.New(`failed to parse Location header "` + secretLocation + `": invalid URL escape "%"`),
			},
			wantCat: CategoryRedirect,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "underlying error text carrying arbitrary token is dropped",
			err: &url.Error{
				Op:  "Get",
				URL: "https://user:" + secretToken + "@api.weixin.qq.com/sns/userinfo?access_token=" + secretToken,
				Err: errors.New("upstream proxy rejected token " + secretToken),
			},
			wantCat: CategoryUnknown,
			wantURL: "https://api.weixin.qq.com/sns/userinfo",
		},
		{
			name: "context canceled preserves sentinel without leaking token",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: context.Canceled,
			},
			wantCat:      CategoryCanceled,
			wantSentinel: context.Canceled,
			wantURL:      "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "deadline exceeded preserves sentinel without leaking token",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: context.DeadlineExceeded,
			},
			wantCat:      CategoryTimeout,
			wantSentinel: context.DeadlineExceeded,
			wantURL:      "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "connection refused classified cleanly",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			},
			wantCat: CategoryConnRefused,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "dns error classified cleanly without echoing host/query",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: &net.DNSError{Err: "no such host " + secretToken, Name: "oauth2.googleapis.com"},
			},
			wantCat: CategoryDNS,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "tls error classified cleanly",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: tls.RecordHeaderError{Msg: "bad tls " + secretToken},
			},
			wantCat: CategoryTLS,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "eof classified cleanly",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: io.ErrUnexpectedEOF,
			},
			wantCat: CategoryEOF,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
		{
			name: "invalid url in url.Error replaced with fixed placeholder",
			err: &url.Error{
				Op:  "parse",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken + "\n",
				Err: errors.New(`net/url: invalid control character in URL`),
			},
			wantCat: CategoryInvalidURL,
			wantURL: "[redacted-url]",
		},
		{
			name:    "non url.Error underlying text containing credential is replaced",
			err:     errors.New("raw transport boom " + secretToken),
			wantCat: CategoryUnknown,
		},
		{
			name: "http ErrUseLastResponse classified as redirect",
			err: &url.Error{
				Op:  "Get",
				URL: "https://oauth2.googleapis.com/tokeninfo?id_token=" + secretToken,
				Err: http.ErrUseLastResponse,
			},
			wantCat: CategoryRedirect,
			wantURL: "https://oauth2.googleapis.com/tokeninfo",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := Classify(tc.err)
			if res.Category != tc.wantCat {
				t.Fatalf("Category = %q, want %q", res.Category, tc.wantCat)
			}
			if res.Err == nil {
				t.Fatal("expected non-nil sanitized error")
			}
			if strings.Contains(res.Err.Error(), secretToken) {
				t.Fatalf("sanitized error leaked secret: %q", res.Err.Error())
			}
			if tc.wantURL != "" {
				var ue *url.Error
				if !errors.As(res.Err, &ue) {
					t.Fatalf("expected *url.Error, got %T", res.Err)
				}
				if ue.URL != tc.wantURL {
					t.Fatalf("url.Error.URL = %q, want %q", ue.URL, tc.wantURL)
				}
			}
			if tc.wantSentinel != nil && !errors.Is(res.Err, tc.wantSentinel) {
				t.Fatalf("expected errors.Is(..., %v) = true, got false (%v)", tc.wantSentinel, res.Err)
			}
			// 幂等性验证：二次脱敏结果应完全安全且保持分类一致。
			second := Classify(res.Err)
			if second.Category != res.Category || strings.Contains(second.Err.Error(), secretToken) {
				t.Fatalf("re-classify broke safety: %+v", second)
			}
		})
	}
}
