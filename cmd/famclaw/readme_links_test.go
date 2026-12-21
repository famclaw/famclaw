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
// content, skipping fenced code blocks and non-file schemes.
func relativeLinkTargets(content string) []string {
	stripped := stripFencedBlocks(content)
	var targets []string
	seen := map[string]bool{}
	for _, m := range readmeLinkRe.FindAllStringSubmatch(stripped, -1) {
		target := strings.TrimSpace(m[2])
		if target == "" || seen[target] {
			continue
		}
		if strings.HasPrefix(target, "#") ||
			strings.HasPrefix(target, "http://") ||
			strings.HasPrefix(target, "https://") ||
			strings.HasPrefix(target, "mailto:") {
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	return targets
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
