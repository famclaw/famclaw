// Machine-readable JSON summary for the opt-in prompt behavioral probes
// (issue #517). Pass -json-summary <path> to the test binary to emit a small
// JSON document after the run:
//
//	go test -tags ollama_behavioral ./internal/prompt/... -count=1 -json-summary /tmp/behavioral.json
//
// Document shape (key order is fixed by the struct field order):
//
//	{
//	  "run_id": "<16 hex chars, unique per run>",
//	  "timestamp": "<RFC3339 UTC>",
//	  "passed": <int>,
//	  "failed": <int>,
//	  "failed_cases": [{"name": "<subtest name>", "summary": "<failure detail>"}]
//	}
//
// When the flag is unset (the default) nothing is written and test behavior
// is unchanged. failed_cases is always a JSON array (empty, never null).
// Failure summaries are truncated to 300 runes.

package prompt

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const maxSummaryMsgLen = 300

var jsonSummaryFlag = flag.String("json-summary", "", "write a machine-readable behavioral test summary JSON to this path")

type failedCase struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

type summaryDoc struct {
	RunID       string       `json:"run_id"`
	Timestamp   string       `json:"timestamp"`
	Passed      int          `json:"passed"`
	Failed      int          `json:"failed"`
	FailedCases []failedCase `json:"failed_cases"`
}

type summaryRecorder struct {
	mu     sync.Mutex
	passed int
	failed int
	cases  []failedCase
}

var behavioralSummary = &summaryRecorder{}

func (r *summaryRecorder) record(name string, failed bool, msgs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if failed {
		r.failed++
		r.cases = append(r.cases, failedCase{Name: name, Summary: summarize(msgs)})
		return
	}
	r.passed++
}

func summarize(msgs []string) string {
	joined := strings.TrimSpace(strings.Join(msgs, "; "))
	if runes := []rune(joined); len(runes) > maxSummaryMsgLen {
		return string(runes[:maxSummaryMsgLen]) + "…"
	}
	return joined
}

func (r *summaryRecorder) doc(runID, timestamp string) summaryDoc {
	r.mu.Lock()
	defer r.mu.Unlock()
	cases := r.cases
	if cases == nil {
		cases = []failedCase{}
	}
	return summaryDoc{RunID: runID, Timestamp: timestamp, Passed: r.passed, Failed: r.failed, FailedCases: cases}
}

func writeSummaryFile(path string, doc summaryDoc) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling summary: %w", err)
	}
	data = append(data, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating summary directory: %w", err)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("writing summary to %s: %w", path, err)
	}
	return nil
}

func newRunID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func TestMain(m *testing.M) {
	code := m.Run()
	if *jsonSummaryFlag != "" {
		doc := behavioralSummary.doc(newRunID(), time.Now().UTC().Format(time.RFC3339))
		if err := writeSummaryFile(*jsonSummaryFlag, doc); err != nil {
			fmt.Fprintf(os.Stderr, "json-summary: %v\n", err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}
