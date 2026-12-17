package reminder

// builtin__add_recurring_reminder — the chat-facing surface for recurring
// schedules (design P1-D). The tool validates and persists a Schedule via
// CreateRecurringSchedule; delivery itself is the scheduler's job (P1-C):
// each due occurrence claims+materializes a one-shot reminder that rides the
// hardened delivery pipeline unchanged.
//
// Role gating mirrors builtin__add_reminder: tool_policy.rego allows every
// role to create a schedule for themselves; the cross-user (for_user) gate
// is enforced here in Go (parents only), never in OPA.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/store"
)

// RecurringToolName is the name of the recurring-reminder tool.
const RecurringToolName = "builtin__add_recurring_reminder"

// ErrScheduleStore marks a persistence failure (as opposed to a validation
// rejection of caller input). Callers that surface these errors to clients
// match it with errors.Is and answer with a generic 5xx, so raw SQL/driver
// detail never reaches a session that did not cause it.
var ErrScheduleStore = errors.New("schedule store failure")

// RecurringTool returns the agentcore.Tool definition for the recurring tool.
func RecurringTool() agentcore.Tool {
	return agentcore.Tool{
		Name:        RecurringToolName,
		Description: "Create a recurring reminder (e.g. 'every wed at 5', 'every 2 days at 7:00', 'every month on day 1 at 9:00'), or pass a raw RRULE subset starting with FREQ=. Optionally bound it ('for 10 times', 'for the next 3 months').",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"recurrence": map[string]any{
					"type":        "string",
					"description": "Recurrence expression: natural language ('every mon, wed and fri at 8:30', 'every 2 days at 7am', 'every month on day 1 at 9:00') or a raw RRULE subset ('FREQ=DAILY;INTERVAL=2;COUNT=10').",
				},
				"message": map[string]any{
					"type":        "string",
					"description": "What to be reminded about, sent on every occurrence",
				},
				"timezone": map[string]any{
					"type":        "string",
					"description": "Optional IANA timezone for the wall-clock times ('America/New_York'). Defaults to the server's local zone ('Local').",
				},
				"bound": map[string]any{
					"type":        "string",
					"description": "Optional end bound, natural-language phrases only: 'for 10 times' or 'for the next 3 months'. Not allowed together with a raw RRULE (use COUNT/UNTIL there).",
				},
				"for_user": map[string]any{
					"type":        "string",
					"description": "Optional: create the schedule for another family member (parent only). Defaults to the current user.",
				},
			},
			"required": []string{"recurrence", "message"},
		},
		Source: "builtin",
		Roles:  []string{"parent", "child"},
	}
}

// CreateRecurringSchedule validates the recurrence expression and persists a
// new schedule whose first fire instant is the rule's next occurrence after
// now. The delivery target (gateway/external-id) is resolved by the caller —
// the chat tool passes the conversation's platform, the web API resolves it
// from the owner's linked gateway accounts. Returns the stored schedule.
func CreateRecurringSchedule(ctx context.Context, db *store.DB, ownerUser, deliveryGateway, deliveryExternalID, deliveryGroupID string, deliveryIsGroup bool, createdBy, recurrence, message, timezone, bound string, now time.Time) (*store.Schedule, error) {
	recurrence = strings.TrimSpace(recurrence)
	message = strings.TrimSpace(message)
	if recurrence == "" {
		return nil, fmt.Errorf("recurrence must not be empty")
	}
	if message == "" {
		return nil, fmt.Errorf("message must not be empty")
	}

	ruleStr, tzName, nextFire, err := InterpretRecurrence(recurrence, bound, timezone, now)
	if err != nil {
		return nil, err
	}

	sch := &store.Schedule{
		OwnerUser:  ownerUser,
		Timezone:   tzName,
		Recurrence: ruleStr,
		Message:    message,
		Gateway:    deliveryGateway,
		ExternalID: deliveryExternalID,
		GroupID:    deliveryGroupID,
		IsGroup:    deliveryIsGroup,
		NextFireAt: nextFire,
		CreatedBy:  createdBy,
	}
	if err := db.CreateSchedule(ctx, sch, now); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrScheduleStore, err)
	}
	return sch, nil
}

// buildRuleString normalizes the two accepted recurrence inputs into the
// stored RRULE-subset string: a raw "FREQ=..." rule passes through (a bound
// phrase with it is rejected rather than silently ignored), and a natural-
// language phrase is parsed (plus an optional "for N times"/"for the next N
// days" bound) and anchored at the first wall-clock occurrence.
func buildRuleString(recurrence, bound string, loc *time.Location, now time.Time) (string, error) {
	// Stored rules look like "DTSTART=20261211T060000;FREQ=DAILY" — raw-RRULE
	// detection must accept FREQ= anywhere in the string, or editing an
	// existing schedule (which round-trips its stored rule) would fail.
	if strings.Contains(strings.ToUpper(recurrence), "FREQ=") {
		if strings.TrimSpace(bound) != "" {
			return "", fmt.Errorf("bound is not supported with a raw RRULE; put COUNT or UNTIL in the rule itself")
		}
		// ParseRRule requires DTSTART; a rule supplied without one anchors at
		// now (wall clock in the schedule's timezone).
		if !strings.Contains(strings.ToUpper(recurrence), "DTSTART=") {
			recurrence = "DTSTART=" + now.In(loc).Format("20060102T150405") + ";" + recurrence
		}
		return recurrence, nil
	}
	// Anchor everything at "now" as seen in the schedule's OWN zone:
	// BuildRRule renders DTSTART from start's wall clock and
	// InterpretRecurrence persists that zone as the schedule timezone, so
	// taking Y/M/D (or the phrase defaults' weekday/hour) from the
	// server-local now would shift every occurrence by the zone offset.
	nowInLoc := now.In(loc)
	spec, err := ParseRecurrencePhrase(recurrence, nowInLoc)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(bound) != "" {
		count, until, err := ParseDurationPhrase(bound, now)
		if err != nil {
			return "", fmt.Errorf("invalid bound: %w", err)
		}
		spec.Count = count
		spec.Until = until
	}
	start := nowInLoc
	if spec.HasTime {
		start = time.Date(nowInLoc.Year(), nowInLoc.Month(), nowInLoc.Day(), spec.Hour, spec.Minute, 0, 0, loc)
	}
	return BuildRRule(spec, start), nil
}

// HandleAddRecurringReminder is the agent builtin handler: it resolves the
// delivery target (the caller's conversation platform, or — parents only —
// another member's most recent gateway) and delegates to
// CreateRecurringSchedule. The JSON result echoes the stored schedule.
func HandleAddRecurringReminder(ctx context.Context, db *store.DB, cfg *config.Config, user *config.UserConfig, gateway, externalID, groupID string, isGroup bool, recurrence, message, timezone, bound, forUser string) (string, error) {
	targetUser := user.Name
	deliveryGateway := gateway
	deliveryExternalID := externalID
	deliveryGroupID := groupID
	deliveryIsGroup := isGroup

	if forUser != "" {
		if user.Role != "parent" {
			return "", fmt.Errorf("only parents can create schedules for other users")
		}
		canonicalTarget, ok := cfg.CanonicalName(forUser)
		if !ok {
			return "", fmt.Errorf("%q is not a configured family member", forUser)
		}
		targetUser = canonicalTarget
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

	sch, err := CreateRecurringSchedule(ctx, db, targetUser, deliveryGateway, deliveryExternalID, deliveryGroupID, deliveryIsGroup, user.Name, recurrence, message, timezone, bound, time.Now())
	if err != nil {
		return "", err
	}

	result := map[string]any{
		"schedule_id":  sch.ID,
		"recurrence":   sch.Recurrence,
		"next_fire_at": sch.NextFireAt.UTC().Format(time.RFC3339),
		"timezone":     sch.Timezone,
		"message":      sch.Message,
		"for_user":     targetUser,
		"status":       sch.ScheduleStatus(),
	}
	// Omitted when the zone cannot be loaded — a local rendering must never
	// contradict the stored timezone name (see FireTimeEcho).
	if echo := FireTimeEcho(sch.NextFireAt, sch.Timezone); echo != "" {
		result["next_fire_at_local"] = echo
	}
	b, _ := json.Marshal(result)
	return string(b), nil
}
