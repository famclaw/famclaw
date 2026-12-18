package usermemory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/agentcore"
)

// Tool names for the builtin user memory tools.
const (
	toolNameRemember   = "builtin__remember_user_memory"
	toolNameRecall     = "builtin__recall_user_memory"
	toolNameForget     = "builtin__forget_user_memory"
	toolNameShare      = "builtin__share_user_memory"
	toolNameListShared = "builtin__list_shared_family_facts"
)

// RememberDefinition returns the tool definition for remembering a user memory.
func RememberDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        toolNameRemember,
		Description: "Remember a fact about the current user (preferences, ongoing context, things they told you to remember). Scoped to this user only. Example: remember_user_memory(category=\"preferences\", label=\"coffee\", value=\"black, no sugar\")",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{"type": "string", "description": "Category name, e.g. 'preferences', 'projects', 'reminders'."},
				"label":    map[string]any{"type": "string", "description": "Short label for the memory: 'coffee', 'project_phoenix', 'mom_birthday'."},
				"value":    map[string]any{"type": "string", "description": "The actual memory content to store."},
			},
			"required": []string{"category", "label", "value"},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child", "age_8_12", "age_13_17", "under_8"},
	}
}

// RecallDefinition returns the tool definition for recalling user memories.
func RecallDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        toolNameRecall,
		Description: "Recall memories for the current user. Optionally filter by category, or search by substring across label, value and category. Returns all memories if both are omitted.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{"type": "string", "description": "Optional category to filter by (e.g. 'preferences')."},
				"query":    map[string]any{"type": "string", "description": "Optional substring to search across label, value and category - use when the user asks about a topic rather than a category."},
			},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child", "age_8_12", "age_13_17", "under_8"},
	}
}

// ForgetDefinition returns the tool definition for forgetting a user memory.
func ForgetDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        toolNameForget,
		Description: "Forget a specific user memory by category and label. Use when the user asks you to forget something or when a memory is outdated.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{"type": "string", "description": "Category of the memory to forget."},
				"label":    map[string]any{"type": "string", "description": "Label of the memory to forget."},
			},
			"required": []string{"category", "label"},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child", "age_8_12", "age_13_17", "under_8"},
	}
}

// ShareDefinition returns the tool definition for sharing a user memory with the family.
func ShareDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        toolNameShare,
		Description: "Promote a user memory to shared scope with the family. This makes the memory visible to all family members.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{"type": "string", "description": "Category of the memory to share."},
				"label":    map[string]any{"type": "string", "description": "Label of the memory to share."},
			},
			"required": []string{"category", "label"},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child", "age_8_12", "age_13_17", "under_8"},
	}
}

// ListSharedDefinition returns the tool definition for listing shared family facts.
func ListSharedDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        toolNameListShared,
		Description: "List all memories that have been promoted to shared scope with the family.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child", "age_8_12", "age_13_17", "under_8"},
	}
}

// hasDisallowedControlChar reports whether s contains a control character.
// When allowWhitespace is true, tab and newline are permitted (free-text values);
// short identifier fields (category, label) allow none.
func hasDisallowedControlChar(s string, allowWhitespace bool) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			if allowWhitespace && (r == '\t' || r == '\n') {
				continue
			}
			return true
		}
	}
	return false
}

// MaxValueChars is the maximum length of a memory value, in characters
// (runes, not bytes).
const MaxValueChars = 2048

// MaxLabelChars is the maximum length of a memory label, in characters
// (runes, not bytes).
const MaxLabelChars = 64

// ValidMemoryValue reports whether s is an acceptable memory value:
// non-empty, within MaxValueChars, and free of disallowed control
// characters (tab and newline are permitted in free-text values).
// Shared with the web handlers so HTTP-surface validation cannot drift
// from the chat-tool validation.
func ValidMemoryValue(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > MaxValueChars {
		return false
	}
	return !hasDisallowedControlChar(s, true)
}

// HandleRemember dispatches the remember_user_memory tool.
func HandleRemember(ctx context.Context, store *Store, userName, category, label, value string) (string, error) {
	if category == "" || label == "" || value == "" {
		return "", fmt.Errorf("category, label, and value are all required")
	}
	if utf8.RuneCountInString(label) > MaxLabelChars {
		return fmt.Sprintf("label too long (max %d chars)", MaxLabelChars), nil
	}
	if utf8.RuneCountInString(value) > MaxValueChars {
		return fmt.Sprintf("value too long (max %d chars)", MaxValueChars), nil
	}
	if hasDisallowedControlChar(category, false) {
		return "category must not contain control characters", nil
	}
	if hasDisallowedControlChar(label, false) {
		return "label must not contain control characters", nil
	}
	if hasDisallowedControlChar(value, true) {
		return "value must not contain control characters", nil
	}

	m := &Memory{
		UserName: userName,
		Category: category,
		Label:    label,
		Value:    value,
	}
	if err := store.UpsertMemory(ctx, m); err != nil {
		return "", fmt.Errorf("remember memory: %w", err)
	}
	return fmt.Sprintf("ok — remembered #%d", m.ID), nil
}

// HandleRecall dispatches the recall_user_memory tool.
func HandleRecall(ctx context.Context, store *Store, userName, category, query string) (string, error) {
	memories, err := store.SearchMemories(ctx, userName, category, query)
	if err != nil {
		return "", fmt.Errorf("recall memories: %w", err)
	}
	if len(memories) == 0 {
		if query != "" {
			if category != "" {
				return fmt.Sprintf("No memories in category %q matching %q.", category, query), nil
			}
			return fmt.Sprintf("No memories matching %q.", query), nil
		}
		if category != "" {
			return fmt.Sprintf("No memories in category %q.", category), nil
		}
		return "No memories stored yet.", nil
	}

	var b strings.Builder
	if category != "" {
		fmt.Fprintf(&b, "Memories in %q:\n", category)
	} else {
		b.WriteString("All memories:\n")
	}

	currentCat := ""
	for _, m := range memories {
		if m.Category != currentCat {
			if currentCat != "" {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "%s:\n", categoryDisplayLabel(m.Category))
			currentCat = m.Category
		}
		fmt.Fprintf(&b, "  - %s: %s\n", m.Label, m.Value)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// HandleForget dispatches the forget_user_memory tool.
func HandleForget(ctx context.Context, store *Store, userName, category, label string) (string, error) {
	if category == "" || label == "" {
		return "", fmt.Errorf("category and label are required")
	}
	err := store.DeleteMemoryByKey(ctx, userName, category, label)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Sprintf("No memory found with category %q and label %q.", category, label), nil
		}
		return "", fmt.Errorf("forget memory: %w", err)
	}
	return "ok — forgotten", nil
}
