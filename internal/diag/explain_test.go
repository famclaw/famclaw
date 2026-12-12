package diag

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
)

func TestClassify_Table(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "deadline exceeded sentinel", err: context.DeadlineExceeded, want: ClassTimeout},
		{name: "canceled wrapped", err: fmt.Errorf("call: %w", context.Canceled), want: ClassCancelled},
		{name: "conn refused sentinel", err: syscall.ECONNREFUSED, want: ClassConnectionRefused},
		{name: "conn refused text", err: errors.New("dial tcp 10.0.0.1: connection refused"), want: ClassConnectionRefused},
		{name: "conn reset sentinel", err: syscall.ECONNRESET, want: ClassConnectionReset},
		{name: "broken pipe text", err: errors.New("write tcp: broken pipe"), want: ClassConnectionReset},
		{name: "eperm sentinel", err: syscall.EPERM, want: ClassPermission},
		{name: "permission denied text", err: errors.New("permission denied"), want: ClassPermission},
		{name: "operation not permitted text", err: errors.New("operation not permitted"), want: ClassPermission},
		{name: "tls certificate", err: errors.New("tls: bad certificate"), want: ClassTLS},
		{name: "x509", err: errors.New(`x509: certificate signed by unknown authority`), want: ClassTLS},
		{name: "rate limited 429", err: errors.New("server returned 429 too many requests"), want: ClassRateLimited},
		{name: "not found 404", err: errors.New("GET returned 404"), want: ClassNotFound},
		{name: "no such file", err: errors.New("open config: no such file or directory"), want: ClassNotFound},
		{name: "sandbox landlock", err: errors.New("landlock: operation denied by sandbox"), want: ClassSandbox},
		{name: "unauthorized 401", err: errors.New("401 unauthorized"), want: ClassAuth},
		{name: "invalid api key", err: errors.New("invalid api key supplied"), want: ClassAuth},
		{name: "unreachable 502", err: errors.New("upstream returned 502 bad gateway"), want: ClassUnavailable},
		{name: "no such host", err: errors.New("lookup mcp.local: no such host"), want: ClassUnavailable},
		{name: "status keyword 401", err: errors.New("upstream responded with status 401"), want: ClassAuth},
		{name: "status keyword 429", err: errors.New("status: 429"), want: ClassRateLimited},
		{name: "http form 503", err: errors.New("gateway said HTTP/1.1 503"), want: ClassUnavailable},
		{name: "parenthesized 403", err: errors.New("unexpected response (403)"), want: ClassAuth},
		{name: "prose number is not a status code", err: errors.New("call failed after 4030ms"), want: ClassUnknown},
		{name: "digits without status context", err: errors.New("job 4041 finished"), want: ClassUnknown},
		{name: "unknown", err: errors.New("something truly weird happened"), want: ClassUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.err); got != tt.want {
				t.Errorf("Classify(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestPlainExplanation_Table(t *testing.T) {
	knownClasses := []string{
		ClassTimeout, ClassConnectionRefused, ClassConnectionReset, ClassTLS,
		ClassAuth, ClassNotFound, ClassRateLimited, ClassPermission,
		ClassSandbox, ClassCancelled, ClassUnavailable, ClassUnknown,
	}
	for _, class := range knownClasses {
		t.Run(class, func(t *testing.T) {
			got := PlainExplanation(class)
			if got == "" {
				t.Fatalf("PlainExplanation(%q) is empty", class)
			}
		})
	}
	t.Run("unknown class falls back to generic", func(t *testing.T) {
		if got := PlainExplanation("not_a_real_class"); got != PlainExplanation(ClassUnknown) {
			t.Errorf("PlainExplanation(unknown) = %q, want generic %q", got, PlainExplanation(ClassUnknown))
		}
	})
	t.Run("empty class falls back to generic", func(t *testing.T) {
		if got := PlainExplanation(""); got != PlainExplanation(ClassUnknown) {
			t.Errorf("PlainExplanation(empty) = %q, want generic %q", got, PlainExplanation(ClassUnknown))
		}
	})
}
