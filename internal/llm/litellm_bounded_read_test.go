package llm

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// countingBody wraps a reader and counts every byte the client consumes,
// so tests can prove the body was bounded (or never read at all).
type countingBody struct {
	r      io.Reader
	count  *atomic.Int64
	closed *atomic.Bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.count.Add(int64(n))
	}
	return n, err
}

func (b *countingBody) Close() error {
	if b.closed != nil {
		b.closed.Store(true)
	}
	return nil
}

// countingTransport serves a fixed response whose body is a counting reader.
type countingTransport struct {
	status int
	body   string
	count  *atomic.Int64
	closed *atomic.Bool
}

func (t *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: t.status,
		Body:       &countingBody{r: strings.NewReader(t.body), count: t.count, closed: t.closed},
		Header:     make(http.Header),
	}, nil
}

// TestLiteLLMBoundedBodyReads is the regression test for the audit finding
// that LiteLLMClient.get buffered the response body with unbounded
// io.ReadAll — a malicious or misconfigured endpoint could make a
// low-memory target allocate in proportion to the response size — and that
// the error body was read even though it is never used. A 200 body over the
// cap must be rejected with an explicit error after reading exactly cap+1
// sentinel bytes (never silently truncated into a confusing parse error);
// the non-200 body must not be read at all.
func TestLiteLLMBoundedBodyReads(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantErr    bool
		wantErrHas string
		wantRead   func(read int64) bool
	}{
		{
			name:       "oversized 200 body is rejected at the cap",
			status:     http.StatusOK,
			body:       strings.Repeat("x", maxModelInfoBodyBytes+1024),
			wantErr:    true,
			wantErrHas: "exceeds",
			wantRead:   func(read int64) bool { return read == maxModelInfoBodyBytes+1 },
		},
		{
			name:     "normal 200 body is read fully",
			status:   http.StatusOK,
			body:     `{"data":[]}`,
			wantErr:  false,
			wantRead: func(read int64) bool { return read == int64(len(`{"data":[]}`)) },
		},
		{
			name:       "non-200 error body is never read",
			status:     http.StatusUnauthorized,
			body:       `{"error":"` + strings.Repeat("secret-", 4096) + `"}`,
			wantErr:    true,
			wantErrHas: "401",
			wantRead:   func(read int64) bool { return read == 0 },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var count atomic.Int64
			var closedFlag atomic.Bool
			c := &LiteLLMClient{
				baseURL: "http://fake/v1",
				apiKey:  "test-key",
				http: &http.Client{Transport: &countingTransport{
					status: tt.status,
					body:   tt.body,
					count:  &count,
					closed: &closedFlag,
				}},
			}

			_, status, err := c.get(context.Background(), "http://fake/v1/model/info", c.parseModelInfo)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.wantErrHas) {
					t.Errorf("error %q should mention %q", err, tt.wantErrHas)
				}
			} else if err != nil {
				t.Fatalf("get: %v", err)
			}
			if status != tt.status {
				t.Errorf("status = %d, want %d", status, tt.status)
			}
			if !tt.wantRead(count.Load()) {
				t.Errorf("body read %d bytes, want bound %v (cap=%d)", count.Load(), describeBound, maxModelInfoBodyBytes)
			}
			if !closedFlag.Load() {
				t.Error("response body was not closed")
			}
		})
	}
}

// describeBound names the expectation in the failure message: the oversized
// case may read exactly cap+1 bytes (the sentinel probe), the normal case
// the full body, and the error case nothing.
const describeBound = "the per-case bound"
