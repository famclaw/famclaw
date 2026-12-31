package usermemory

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// Snapshot is a read-only view of a user's memories for prompt injection.
// Built by AlwaysInjectedSnapshot. A nil Snapshot is treated as empty.
type Snapshot struct {
	// MemoriesByCategory maps category name -> memories for that category.
	MemoriesByCategory map[string][]Memory

	// unavailable is set by UnavailableSnapshot() and renders a notice.
	unavailable bool
}

// UnavailableSnapshot returns the sentinel used when the snapshot DB read fails.
// memoryComponent renders this as a system-level notice.
func UnavailableSnapshot() *Snapshot {
	return &Snapshot{unavailable: true}
}

// IsEmpty reports whether the snapshot would render to nothing.
// The unavailable sentinel is NOT empty (it has a notice to render).
func (s *Snapshot) IsEmpty() bool {
	if s == nil {
		return true
	}
	if s.unavailable {
		return false
	}
	for _, rows := range s.MemoriesByCategory {
		if len(rows) > 0 {
			return false
		}
	}
	return true
}

const unavailableNotice = "<user_memory>\nmemory context temporarily unavailable — operating without personal memory\n</user_memory>"

// DefaultCoreBudgetChars is the character budget of the always-injected
// core memory block when config memory.core_budget_chars is unset (<=0).
// Memories beyond the budget stay reachable via builtin__recall_user_memory.
const DefaultCoreBudgetChars = 2000

const coreOverflowNote = "Additional memories are available via the builtin__recall_user_memory tool."

// RenderCore produces the bounded system-prompt block (issue #556).
// Pinned memories are always included; unpinned memories fill the remaining
// char budget most-recently-updated first. Anything that does not fit is
// omitted and surfaced through a recall-tool note. budget <= 0 selects
// DefaultCoreBudgetChars; a negative budget opts out of capping entirely and
// renders everything (legacy behavior). A nil/empty snapshot renders "".
func (s *Snapshot) RenderCore(budget int) string {
	if s == nil {
		return ""
	}
	if s.unavailable {
		return unavailableNotice
	}
	if s.IsEmpty() {
		return ""
	}
	if budget == 0 {
		budget = DefaultCoreBudgetChars
	}
	if budget < 0 {
		return s.Render()
	}

	all := make([]Memory, 0, 64)
	for _, rows := range s.MemoriesByCategory {
		all = append(all, rows...)
	}
	// Priority order: pinned first, then most recently updated, then
	// deterministic tie-breakers so repeated renders are stable.
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Pinned != all[j].Pinned {
			return all[i].Pinned
		}
		if !all[i].UpdatedAt.Equal(all[j].UpdatedAt) {
			return all[i].UpdatedAt.After(all[j].UpdatedAt)
		}
		if all[i].ID != all[j].ID {
			return all[i].ID < all[j].ID
		}
		return all[i].Label < all[j].Label
	})

	const wrapperLen = len("<user_memory>\n</user_memory>") +
		len("Older background memories — the current and recent conversation takes precedence over these.\n")
	used := wrapperLen + len(coreOverflowNote) + 1
	// Pinned memories get priority headroom (up to 4× budget) so the most
	// important facts always fit, but they are still bounded — an unbounded
	// pinned set could blow the context window on small local models.
	pinnedCap := 4 * budget
	pinnedUsed := 0
	var selected []Memory
	omitted := 0
	// The rendered block also emits a per-category header ("- Category:")
	// and a trailing ".\n"; charge that overhead once per category so the
	// emitted block stays within the configured budget.
	chargedCat := make(map[string]bool, 8)
	catOverhead := func(c string) int { return len("- "+categoryDisplayLabel(c)+":") + 2 }
	for _, m := range all {
		itemLen := len(renderMemoryItem(m)) + 2 // separator + newline
		overhead := 0
		if !chargedCat[m.Category] {
			overhead = catOverhead(m.Category)
		}
		total := itemLen + overhead
		if m.Pinned {
			if pinnedUsed+total > pinnedCap {
				omitted++
				continue
			}
			selected = append(selected, m)
			used += total
			pinnedUsed += total
			chargedCat[m.Category] = true
			continue
		}
		if used+total <= budget {
			selected = append(selected, m)
			used += total
			chargedCat[m.Category] = true
			continue
		}
		omitted++
	}

	var b strings.Builder
	b.WriteString("<user_memory>\n")
	b.WriteString("Older background memories — the current and recent conversation takes precedence over these.\n")
	cats := make([]string, 0, 8)
	seen := make(map[string]bool, len(selected))
	for _, m := range selected {
		if !seen[m.Category] {
			seen[m.Category] = true
			cats = append(cats, m.Category)
		}
	}
	sort.Strings(cats)
	for _, c := range cats {
		fmt.Fprintf(&b, "- %s:", categoryDisplayLabel(c))
		first := true
		for _, m := range selected {
			if m.Category != c {
				continue
			}
			sep := " "
			if !first {
				sep = ". "
				first = false
			}
			fmt.Fprintf(&b, "%s%s", sep, renderMemoryItem(m))
		}
		b.WriteString(".\n")
	}
	if omitted > 0 {
		b.WriteString(coreOverflowNote + "\n")
	}
	b.WriteString("</user_memory>")
	return b.String()
}

// renderMemoryItem renders one memory as "label — value" without category
// grouping or trailing punctuation, so both Render and RenderCore share it.
func renderMemoryItem(m Memory) string {
	return fmt.Sprintf("%s — %s", m.Label, m.Value)
}

// Render produces the system-prompt-ready block. Opening and closing
// <user_memory> tags are always present when Render returns a non-empty string.
// Ordering is deterministic: categories alpha, labels alpha within each.
func (s *Snapshot) Render() string {
	if s == nil {
		return ""
	}
	if s.unavailable {
		return unavailableNotice
	}
	if s.IsEmpty() {
		return ""
	}

	cats := make([]string, 0, len(s.MemoriesByCategory))
	for c := range s.MemoriesByCategory {
		if len(s.MemoriesByCategory[c]) > 0 {
			cats = append(cats, c)
		}
	}
	sort.Strings(cats)

	var b strings.Builder
	b.WriteString("<user_memory>\n")
	b.WriteString("Older background memories — the current and recent conversation takes precedence over these.\n")
	for _, c := range cats {
		rows := s.MemoriesByCategory[c]
		sort.SliceStable(rows, func(i, j int) bool {
			return rows[i].Label < rows[j].Label
		})

		label := categoryDisplayLabel(c)
		fmt.Fprintf(&b, "- %s:", label)
		for i, m := range rows {
			sep := " "
			if i > 0 {
				sep = ". "
			}
			fmt.Fprintf(&b, "%s%s", sep, renderMemoryItem(m))
		}
		b.WriteString(".\n")
	}
	b.WriteString("</user_memory>")
	return b.String()
}

// categoryDisplayLabel makes "preferences" -> "Preferences",
// "ongoing_context" -> "Ongoing context".
func categoryDisplayLabel(name string) string {
	if name == "" {
		return name
	}
	words := strings.Split(name, "_")
	if len(words[0]) > 0 {
		words[0] = strings.ToUpper(words[0][:1]) + words[0][1:]
	}
	return strings.Join(words, " ")
}

// AlwaysInjectedSnapshot reads all memories for a specific user.
// Orphan rows (unknown user) are excluded and logged via slog.Warn.
func (s *Store) AlwaysInjectedSnapshot(ctx context.Context, userName string) (*Snapshot, error) {
	rows, err := s.db.SQL().QueryContext(ctx, `
		SELECT id, user_name, category, label, value, pinned, created_at, updated_at
		FROM user_memories WHERE user_name = ?
		ORDER BY category, label`, userName)
	if err != nil {
		return nil, fmt.Errorf("snapshot query: %w", err)
	}
	defer rows.Close()

	out := &Snapshot{MemoriesByCategory: make(map[string][]Memory)}
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			return nil, fmt.Errorf("snapshot scan: %w", err)
		}
		if m.UserName != userName {
			slog.Warn("user_memories: user_name mismatch, skipping",
				"expected", userName, "got", m.UserName, "id", m.ID)
			continue
		}
		out.MemoriesByCategory[m.Category] = append(out.MemoriesByCategory[m.Category], m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("snapshot iterate: %w", err)
	}
	return out, nil
}
