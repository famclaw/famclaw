package reminder

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/store"
)

// ToolName is the name of the reminder tool.
const ToolName = "builtin__add_reminder"

// Tool returns the agentcore.Tool definition for the add_reminder tool.
func Tool() agentcore.Tool {
	return agentcore.Tool{
		Name:        ToolName,
		Description: "Set a reminder for yourself or another family member. Specify when (relative like 'in 2 hours' or 'in 2 days at 17:00', day-based like 'tomorrow 9:00 am' or 'monday 10:00', or shorthand '30m') and the message to be reminded of.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"when": map[string]any{
					"type":        "string",
					"description": "When to remind (e.g., 'in 2 hours', 'at 14:30', 'tomorrow 9:00 am', 'monday 10:00', 'in 3 days at 17:00'). For a date more than a day out, include the exact time of day (e.g., 'in 2 days at 5:00 pm'); a bare 'in N days' reminds at the current time N days from now.",
				},
				"message": map[string]any{
					"type":        "string",
					"description": "What to be reminded about",
				},
				"for_user": map[string]any{
					"type":        "string",
					"description": "Optional: set reminder for another family member (parent only). Defaults to the current user.",
				},
			},
			"required": []string{"when", "message"},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child"},
	}
}

// HandleAddReminder creates a reminder and stores it in the database.
// The agent's makeBuiltinHandler should call this with the appropriate deps.
// For cross-user reminders (forUser set), the target user's most recent
// gateway and external_id are resolved from the store so the scheduler can
// deliver proactively through the right platform. The setter's gateway/
// external_id are preserved in SetterGateway/SetterExternalID so that
// confirmations, delivery receipts, and audit can route back to the person
// who created the reminder.
func HandleAddReminder(ctx context.Context, db *store.DB, cfg *config.Config, user *config.UserConfig, gateway, externalID, groupID string, isGroup bool, when, message, forUser string) (string, error) {
	// Parse the time
	now := time.Now()
	dueAt, err := ParseTime(when, now, time.Local)
	if err != nil {
		return "", fmt.Errorf("invalid time: %w", err)
	}

	// Validate due time is in the future
	if dueAt.Before(now) || dueAt.Equal(now) {
		return "", fmt.Errorf("reminder time must be in the future")
	}

	// Determine target user
	targetUser := user.Name
	// deliveryGateway/deliveryExternalID are where the reminder will be
	// SENT (the target's platform). The setter's gateway/externalID stay
	// in the original variables for the SetterGateway/SetterExternalID
	// fields.
	deliveryGateway := gateway
	deliveryExternalID := externalID
	deliveryGroupID := groupID
	deliveryIsGroup := isGroup

	if forUser != "" {
		if user.Role != "parent" {
			return "", fmt.Errorf("only parents can set reminders for other users")
		}
		// Resolve the target to its canonical configured name. The model may
		// pass a display name or any case variant ("Julia", "DEP"); all
		// persistence layers store the lowercase config Name ("julia"), so a
		// case-sensitive lookup with the raw string would miss. An unknown
		// name is a clear error — never a silent no-op.
		canonicalTarget, ok := cfg.CanonicalName(forUser)
		if !ok {
			return "", fmt.Errorf("%q is not a configured family member", forUser)
		}
		targetUser = canonicalTarget
		// Look up the target user's most recent gateway + external_id so
		// the scheduler can deliver proactively. If they have no recorded
		// gateway, report it honestly rather than guessing a destination.
		targetGateway, targetExternalID, err := db.MostRecentGatewayAndExternalIDForUser(ctx, targetUser)
		if err != nil {
			return "", fmt.Errorf("resolving gateway for %s: %w", targetUser, err)
		}
		if targetGateway == "" || targetExternalID == "" {
			return "", fmt.Errorf("%s has no linked gateway account to send through, so I don't know how to reach them on any gateway", targetUser)
		}
		deliveryGateway = targetGateway
		deliveryExternalID = targetExternalID
		deliveryGroupID = ""
		deliveryIsGroup = false
	}

	reminder := &store.Reminder{
		UserName:         targetUser,
		Gateway:          deliveryGateway,
		ExternalID:       deliveryExternalID,
		GroupID:          deliveryGroupID,
		IsGroup:          deliveryIsGroup,
		Message:          message,
		DueAt:            dueAt,
		CreatedAt:        now,
		Dispatched:       false,
		SetterGateway:    gateway,
		SetterExternalID: externalID,
	}

	if err := db.CreateReminder(ctx, reminder); err != nil {
		return "", fmt.Errorf("creating reminder: %w", err)
	}

	// Resolve the explicit IANA timezone name for the confirmation payload so
	// the user can verify the exact wall-clock fire time ("due_at 17:00-05:00
	// in America/New_York") instead of trusting an opaque offset. One-shot
	// reminders always fire in the server's local zone; TimezoneName gives it
	// a stable, loadable name when the host provides one.
	tzName, tzErr := TimezoneName("")
	if tzErr != nil {
		tzName = "Local"
	}

	result := map[string]any{
		"reminder_id":    reminder.ID,
		"due_at":         dueAt.Format(time.RFC3339),
		"timezone":       tzName,
		"message":        message,
		"for_user":       targetUser,
		"setter_gateway": gateway,
		"status":         "scheduled",
	}
	b, _ := json.Marshal(result)
	return string(b), nil
}
