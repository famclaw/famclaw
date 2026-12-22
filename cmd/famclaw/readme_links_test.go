package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// readmeLinkRe matches inline markdown links: [label](target)
var readmeLinkRe = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// stripFencedBlocks removes fenced code blocks (``` or ~~~ fences) so their
// contents are never scanned for markdown links.
func stripFencedBlocks(content string) string {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	inFence := false
	var fenceMarker string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			inFence = true
			fenceMarker = trimmed[:3]
			continue
		}
		if inFence {
			if strings.HasPrefix(trimmed, fenceMarker) {
				inFence = false
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// relativeLinkTargets extracts relative file targets from markdown links in
// content, skipping fenced code blocks and non-file schemes. In-page fragments
// and query strings are stripped before the existence check, so anchor links
// like docs/AGENT_SETUP.md#section resolve against the file, not the fragment.
func relativeLinkTargets(content string) []string {
	stripped := stripFencedBlocks(content)
	var targets []string
	seen := map[string]bool{}
	for _, m := range readmeLinkRe.FindAllStringSubmatch(stripped, -1) {
		target := strings.TrimSpace(m[2])
		if target == "" || seen[target] {
			continue
		}
		if strings.HasPrefix(target, "http://") ||
			strings.HasPrefix(target, "https://") ||
			strings.HasPrefix(target, "mailto:") {
			continue
		}
		path := target
		if i := strings.IndexAny(path, "#?"); i >= 0 {
			path = path[:i]
		}
		if path == "" {
			continue // pure in-page anchor or query-only link
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		targets = append(targets, path)
	}
	return targets
}

// TestRelativeLinkTargetsSkipsNonFileAndStripsAnchors covers the scanner's
// target-classification rules: absolute schemes and pure anchors are skipped,
// while fragments and query strings on relative file links are stripped so the
// file part is what gets existence-checked.
func TestRelativeLinkTargetsSkipsNonFileAndStripsAnchors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "fragment stripped from file link",
			content: "[setup](docs/AGENT_SETUP.md#configuration-hot-reload)",
			want:    []string{"docs/AGENT_SETUP.md"},
		},
		{
			name:    "query stripped from file link",
			content: "[doc](docs/FAQ.md?raw=1)",
			want:    []string{"docs/FAQ.md"},
		},
		{
			name:    "pure anchor skipped",
			content: "[top](#how-it-works)",
			want:    nil,
		},
		{
			name:    "absolute schemes skipped",
			content: "[gh](https://github.com/x) [mail](mailto:a@b) ",
			want:    nil,
		},
		{
			name:    "duplicate file targets deduplicated",
			content: "[a](docs/x.md#one) [b](docs/x.md#two)",
			want:    []string{"docs/x.md"},
		},
		{
			name:    "links inside fenced blocks ignored",
			content: "```\n[setup](./docs/AGENT_SETUP.md)\n```\n[real](LICENSE)",
			want:    []string{"LICENSE"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := relativeLinkTargets(tc.content)
			if len(got) != len(tc.want) {
				t.Fatalf("relativeLinkTargets() = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("relativeLinkTargets() = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestReadmeRelativeLinksResolve guards against stale documentation links in
// README.md (issue #521): every relative markdown link must point to a file
// that exists in the repository.
func TestReadmeRelativeLinksResolve(t *testing.T) {
	readmePath := filepath.Join("..", "..", "README.md")
	data, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("reading README.md: %v", err)
	}

	targets := relativeLinkTargets(string(data))
	if len(targets) == 0 {
		t.Fatal("no relative links found in README.md — link scanner may be broken")
	}

	tests := make([]struct{ target string }, 0, len(targets))
	for _, target := range targets {
		tests = append(tests, struct{ target string }{target: target})
	}

	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			path := filepath.Join(filepath.Dir(readmePath), filepath.FromSlash(tc.target))
			if _, err := os.Stat(path); err != nil {
				t.Errorf("README.md relative link %q does not resolve to %s: %v", tc.target, path, err)
			}
		})
	}
}
