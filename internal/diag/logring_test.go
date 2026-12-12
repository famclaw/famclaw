package diag

import (
	"strings"
	"testing"
)

func TestLogRing_Table(t *testing.T) {
	tests := []struct {
		name    string
		cap     int
		writes  []string
		limit   int
		want    []string // newest first; nil means "check length only"
		wantLen int
	}{
		{
			name:    "lines newest first",
			cap:     0,
			writes:  []string{"alpha\n", "beta\n", "gamma\n"},
			limit:   0,
			want:    []string{"gamma", "beta", "alpha"},
			wantLen: 3,
		},
		{
			name:    "partial line buffered until newline",
			cap:     0,
			writes:  []string{"hel", "lo\n"},
			limit:   0,
			want:    []string{"hello"},
			wantLen: 1,
		},
		{
			name:    "partial without newline not returned",
			cap:     0,
			writes:  []string{"complete\n", "partial-no-newline"},
			limit:   0,
			want:    []string{"complete"},
			wantLen: 1,
		},
		{
			name:    "capacity drops oldest",
			cap:     2,
			writes:  []string{"one\n", "two\n", "three\n"},
			limit:   0,
			want:    []string{"three", "two"},
			wantLen: 2,
		},
		{
			name:    "limit bounds output",
			cap:     0,
			writes:  []string{"a\n", "b\n", "c\n"},
			limit:   2,
			want:    []string{"c", "b"},
			wantLen: 2,
		},
		{
			name:    "secrets redacted at read time",
			cap:     0,
			writes:  []string{"login failed api_key=supersecret123 from https://api.example.com/v1\n"},
			limit:   0,
			wantLen: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ring := NewLogRing(tt.cap)
			for _, w := range tt.writes {
				n, err := ring.Write([]byte(w))
				if err != nil {
					t.Fatalf("Write(%q): %v", w, err)
				}
				if n != len(w) {
					t.Errorf("Write(%q) returned n=%d", w, n)
				}
			}
			got := ring.Lines(tt.limit)
			if len(got) != tt.wantLen {
				t.Fatalf("Lines(%d) returned %d lines %v, want %d", tt.limit, len(got), got, tt.wantLen)
			}
			if tt.want != nil {
				for i, w := range tt.want {
					if got[i] != w {
						t.Errorf("line %d = %q, want %q", i, got[i], w)
					}
				}
			}
			if strings.Contains(tt.name, "redacted") {
				line := got[0]
				for _, bad := range []string{"supersecret123", "api.example.com"} {
					if strings.Contains(line, bad) {
						t.Errorf("captured line leaked %q: %s", bad, line)
					}
				}
				if !strings.Contains(line, redactedText) || !strings.Contains(line, redactedURL) {
					t.Errorf("captured line missing redaction markers: %s", line)
				}
			}
		})
	}
}
