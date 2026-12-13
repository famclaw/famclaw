package diag

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRedact_Table(t *testing.T) {
	// Fixture secrets use the placeholder shapes allowed by
	// .github/scripts/check-private-details.sh (sk-test-, fake…, …) so the
	// CI privacy scanner treats them as test data; the redaction regexes
	// still see realistic vendor-token shapes at runtime.
	tests := []struct {
		name string
		in   string
		// substrings that must NOT appear in the redacted output
		notContain []string
		// substrings that MUST appear (structure markers preserved)
		contain []string
	}{
		{
			name:       "openai-style key",
			in:         "failed with sk-test-abcdefgh1234567890 key",
			notContain: []string{"sk-test-abcdefgh1234567890"},
			contain:    []string{redactedText},
		},
		{
			name:       "github token",
			in:         "ghp_fake1234567890abcdefghijklmn rejected",
			notContain: []string{"ghp_fake1234567890abcdefghijklmn"},
			contain:    []string{redactedText},
		},
		{
			name:       "telegram bot token",
			in:         "bot 123456789:AAHdqTcvCH1vGWJxfSeof5DsDl5paKCPnk unauthorized",
			notContain: []string{"123456789:AAHdqTcvCH1vGWJxfSeof5DsDl5paKCPnk"},
			contain:    []string{redactedText},
		},
		{
			name:       "url wholesale",
			in:         `POST https://api.example.com/v1/chat?token=abc123 failed`,
			notContain: []string{"api.example.com", "abc123"},
			contain:    []string{redactedURL},
		},
		{
			name:       "url with embedded credentials",
			in:         "dial https://user:pass@internal.example.com:8443/mcp timeout",
			notContain: []string{"user:pass@internal.example.com", "internal.example.com"},
			contain:    []string{redactedURL},
		},
		{
			name:       "email",
			in:         "notify user@example.com about failure",
			notContain: []string{"user@example.com"},
			contain:    []string{redactedMail},
		},
		{
			name:       "bearer header",
			in:         "Authorization: Bearer abcdefghijklmnopqrst",
			notContain: []string{"abcdefghijklmnopqrst"},
			contain:    []string{redactedText},
		},
		{
			name:       "basic auth header",
			in:         "upstream 401 for Authorization: Basic Zm9vOmJhcg== retry later", // fake basic-auth creds
			notContain: []string{"Zm9vOmJhcg=="},
			contain:    []string{redactedText},
		},
		{
			name:       "prose after basic is not a credential",
			in:         "basic authentication failed after the proxy upgrade",
			notContain: []string{redactedText, redactedURL, redactedMail},
			contain:    []string{"basic authentication failed"},
		},
		{
			name:       "aws access key id",
			in:         "aws sdk: AKIAFAKEKEY123456789 rejected signature", // fake AWS key shape
			notContain: []string{"AKIAFAKEKEY123456789"},                   // fake key shape repeated in the assertion
			contain:    []string{redactedText},
		},
		{
			name:       "non-http URL schemes redacted wholesale",
			in:         "dial postgres://fake:fake@db.internal:5432/app, wss://gw.internal/stream and grpc://svc.internal:9000/rpc all failed",
			notContain: []string{"db.internal", "gw.internal", "svc.internal", "fake:fake@"},
			contain:    []string{redactedURL},
		},
		{
			name:       "mixed-case URL schemes redacted wholesale",
			in:         "dial HTTPS://user:pass@api.example.com/v1?token=abc and WSS://GW.internal/stream failed",
			notContain: []string{"HTTPS://", "GW.internal", "token=abc"},
			contain:    []string{redactedURL},
		},
		{
			name:       "key=value secret",
			in:         "upstream rejected api_key=supersecret123 value",
			notContain: []string{"supersecret123"},
			contain:    []string{"api_key=" + redactedText}, // fake kv shape
		},
		{
			name:       "quoted password",
			in:         `login failed password: "fake-hunter2-value"`,
			notContain: []string{"fake-hunter2-value"},
			contain:    []string{redactedText},
		},
		{
			name:       "plain text untouched",
			in:         "connection refused while reaching the calendar server",
			notContain: []string{redactedText, redactedURL, redactedMail},
			contain:    []string{"connection refused"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Redact(tt.in)
			for _, bad := range tt.notContain {
				if strings.Contains(got, bad) {
					t.Errorf("Redact(%q) leaked %q\ngot: %s", tt.in, bad, got)
				}
			}
			for _, want := range tt.contain {
				if !strings.Contains(got, want) {
					t.Errorf("Redact(%q) missing %q\ngot: %s", tt.in, want, got)
				}
			}
		})
	}
}

func TestRedactError_Table(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		checkFn func(t *testing.T, got string)
	}{
		{name: "nil error", err: nil, want: ""},
		{
			name: "plain error",
			err:  errors.New("connection refused"),
			want: "connection refused",
		},
		{
			name: "error with URL and key",
			err:  fmt.Errorf(`fetch https://api.example.com/v1 failed: api_key=sk-test-abcdefghijklmnop`),
			checkFn: func(t *testing.T, got string) {
				t.Helper()
				for _, bad := range []string{"api.example.com", "sk-test-abcdefghijklmnop"} {
					if strings.Contains(got, bad) {
						t.Errorf("RedactError leaked %q\ngot: %s", bad, got)
					}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactError(tt.err)
			if tt.want != "" && got != tt.want {
				t.Errorf("RedactError() = %q, want %q", got, tt.want)
			}
			if tt.checkFn != nil {
				tt.checkFn(t, got)
			}
		})
	}
}
