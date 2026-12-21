package prompt

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestRecorder() *summaryRecorder {
	return &summaryRecorder{}
}

func testDoc(r *summaryRecorder) string {
	doc := r.doc("test-run-id", "2026-12-21T00:00:00Z")
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return string(data) + "\n"
}

func TestSummaryDocSerialization(t *testing.T) {
	tests := []struct {
		name   string
		record func(r *summaryRecorder)
		want   string
	}{
		{
			name:   "all-pass run emits empty failed_cases array",
			record: func(r *summaryRecorder) { r.record("probeA/parent", false, nil); r.record("probeB/child", false, nil) },
			want: `{
  "run_id": "test-run-id",
  "timestamp": "2026-12-21T00:00:00Z",
  "passed": 2,
  "failed": 0,
  "failed_cases": []
}
`,
		},
		{
			name: "failed case is serialized with name and summary",
			record: func(r *summaryRecorder) {
				r.record("probeA/parent", false, nil)
				r.record("probeA/child_under_8", true, []string{`probeA child_under_8: response missing "family".`})
			},
			want: `{
  "run_id": "test-run-id",
  "timestamp": "2026-12-21T00:00:00Z",
  "passed": 1,
  "failed": 1,
  "failed_cases": [
    {
      "name": "probeA/child_under_8",
      "summary": "probeA child_under_8: response missing \"family\"."
    }
  ]
}
`,
		},
		{
			name: "multiple failures keep completion order",
			record: func(r *summaryRecorder) {
				r.record("first/parent", true, []string{"boom"})
				r.record("second/parent", true, []string{"bang", "kapow"})
			},
			want: `{
  "run_id": "test-run-id",
  "timestamp": "2026-12-21T00:00:00Z",
  "passed": 0,
  "failed": 2,
  "failed_cases": [
    {
      "name": "first/parent",
      "summary": "boom"
    },
    {
      "name": "second/parent",
      "summary": "bang; kapow"
    }
  ]
}
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestRecorder()
			tt.record(r)
			if got := testDoc(r); got != tt.want {
				t.Errorf("summary JSON mismatch:\ngot:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestSummarizeTruncation(t *testing.T) {
	tests := []struct {
		name string
		msgs []string
		want string
	}{
		{name: "short message passes through", msgs: []string{"missing \"family\""}, want: "missing \"family\""},
		{name: "empty message joins to empty string", msgs: []string{""}, want: ""},
		{name: "long message truncated to 300 runes with ellipsis", msgs: []string{strings.Repeat("x", 400)}, want: strings.Repeat("x", maxSummaryMsgLen) + "…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := summarize(tt.msgs); got != tt.want {
				t.Errorf("summarize() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWriteSummaryFile(t *testing.T) {
	tests := []struct {
		name    string
		path    func(t *testing.T, dir string) string
		wantErr bool
	}{
		{
			name: "writes into existing directory",
			path: func(t *testing.T, dir string) string { return filepath.Join(dir, "out.json") },
		},
		{
			name: "creates missing parent directories",
			path: func(t *testing.T, dir string) string { return filepath.Join(dir, "nested", "summary", "out.json") },
		},
		{
			name: "errors when parent path is a regular file",
			path: func(t *testing.T, dir string) string {
				blocker := filepath.Join(dir, "blocker")
				if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
					t.Fatalf("seeding blocker file: %v", err)
				}
				return filepath.Join(blocker, "out.json")
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tt.path(t, dir)
			doc := summaryDoc{RunID: "r", Timestamp: "2026-12-21T00:00:00Z", Passed: 1, FailedCases: []failedCase{}}
			err := writeSummaryFile(path, doc)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error writing to %s, got nil", path)
				}
				return
			}
			if err != nil {
				t.Fatalf("writeSummaryFile: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading summary: %v", err)
			}
			var got summaryDoc
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshaling summary: %v", err)
			}
			if got.RunID != "r" || got.Passed != 1 || got.FailedCases == nil {
				t.Errorf("round-trip mismatch: %+v", got)
			}
		})
	}
}
