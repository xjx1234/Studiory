package resp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/pkg/errcode"

	"github.com/gin-gonic/gin"
)

func TestOKWritesUnifiedResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	OK(c, gin.H{"foo": "bar"})

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var body Response
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body.Code != 0 {
		t.Fatalf("expected code 0, got %d", body.Code)
	}
	if body.Data == nil {
		t.Fatal("expected data not nil")
	}
}

func TestFailWritesErrorResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	Fail(c, errcode.ErrUnauthorized)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	var body Response
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body.Code != errcode.ErrUnauthorized.Code {
		t.Fatalf("expected code %d, got %d", errcode.ErrUnauthorized.Code, body.Code)
	}
	if body.Data != nil {
		t.Fatal("expected data nil on error")
	}
}

func TestFailNilErrorFallsBackToInternalAndPreservesTimeout503(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, name := range []string{"Fail", "FailWithMessage", "FailWithData"} {
		t.Run(name+"/nil", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

			switch name {
			case "Fail":
				Fail(c, nil)
			case "FailWithMessage":
				FailWithMessage(c, nil, "custom fallback")
			case "FailWithData":
				FailWithData(c, nil, gin.H{"detail": "x"})
			}

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
			}
			var body Response
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if body.Code != errcode.ErrInternal.Code {
				t.Fatalf("code = %d, want %d", body.Code, errcode.ErrInternal.Code)
			}
			if name == "FailWithMessage" && body.Message != "custom fallback" {
				t.Fatalf("message = %q, want custom fallback", body.Message)
			}
		})
	}

	t.Run("timeout preserves 503 for Fail and FailWithData", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		for _, withData := range []bool{false, true} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

			if withData {
				FailWithData(c, nil, gin.H{"step": "ready"})
			} else {
				Fail(c, nil)
			}

			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("withData=%v: status = %d, want 503 (body=%s)", withData, w.Code, w.Body.String())
			}
			var body Response
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if body.Code != errcode.ErrServiceUnavailable.Code {
				t.Fatalf("withData=%v: code = %d, want %d", withData, body.Code, errcode.ErrServiceUnavailable.Code)
			}
		}
	})
}
