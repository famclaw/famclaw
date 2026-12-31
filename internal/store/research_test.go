package store

import (
	"context"
	"testing"
	"time"
)

// TestResearchStatus_CheckpointFields verifies that the durable checkpoint
// columns (issue #557) round-trip through Upsert/Get: preset, tools,
// handoff_payload, artifact_refs, and the attempts counter.
func TestResearchStatus_CheckpointFields(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		record *ResearchStatus
	}{
		{
			name: "running record with preset and tools",
			record: &ResearchStatus{
				UserName: "dep", AgentID: "agent-1", Prompt: "find odyssey",
				Status: ResearchStatusRunning, Preset: "research",
				Tools:   `["web_fetch","web_search"]`,
				Gateway: "telegram", ChatID: "chat-1",
				CreatedAt: now, StartedAt: now,
			},
		},
		{
			name: "terminal record with handoff payload and artifacts",
			record: &ResearchStatus{
				UserName: "dep", AgentID: "agent-2", Prompt: "deep research",
				Status: ResearchStatusCompleted, Result: "the answer",
				Deliverable: "🔬 Research complete:\nthe answer", Delivered: true,
				Preset:         "browser_task",
				Tools:          `["web_fetch"]`,
				HandoffPayload: `{"agent_id":"agent-2","status":"completed"}`,
				ArtifactRefs:   `["/sandbox/report.md"]`,
				Gateway:        "discord", ChatID: "user-9",
				CreatedAt: now, StartedAt: now, EndedAt: &now,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.UpsertResearchStatus(tc.record); err != nil {
				t.Fatalf("UpsertResearchStatus: %v", err)
			}
			got, err := db.GetResearchStatus(ctx, tc.record.UserName, tc.record.AgentID)
			if err != nil || got == nil {
				t.Fatalf("GetResearchStatus: err=%v got=%v", err, got)
			}
			if got.Attempts != 1 {
				t.Errorf("Attempts = %d, want 1 on first insert", got.Attempts)
			}
			if got.Preset != tc.record.Preset {
				t.Errorf("Preset = %q, want %q", got.Preset, tc.record.Preset)
			}
			if got.Tools != tc.record.Tools {
				t.Errorf("Tools = %q, want %q", got.Tools, tc.record.Tools)
			}
			if got.HandoffPayload != tc.record.HandoffPayload {
				t.Errorf("HandoffPayload = %q, want %q", got.HandoffPayload, tc.record.HandoffPayload)
			}
			if got.ArtifactRefs != tc.record.ArtifactRefs {
				t.Errorf("ArtifactRefs = %q, want %q", got.ArtifactRefs, tc.record.ArtifactRefs)
			}
		})
	}
}

// TestResearchStatus_AttemptsCountersRestarts verifies that re-starting the
// same (user_name, agent_id) task after a terminal state increments the
// attempts counter (the scheduler's ID counter resets on restart, so IDs get
// reused), while terminal updates never inflate it.
func TestResearchStatus_AttemptsCountersRestarts(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	start := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusRunning, Preset: "research", Tools: `["web_fetch"]`,
		Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now,
	}
	if err := db.UpsertResearchStatus(start); err != nil {
		t.Fatalf("first start: %v", err)
	}

	terminal := *start
	terminal.Status = ResearchStatusCompleted
	terminal.Result = "done"
	terminal.HandoffPayload = `{"agent_id":"agent-1","status":"completed"}`
	terminal.ArtifactRefs = `["/sandbox/report.md"]`
	terminal.EndedAt = &now
	if err := db.UpsertResearchStatus(&terminal); err != nil {
		t.Fatalf("terminal: %v", err)
	}

	// Re-start after the terminal state (ID reuse after a restart).
	restart := *start
	restart.CreatedAt = now.Add(time.Hour)
	restart.StartedAt = now.Add(time.Hour)
	if err := db.UpsertResearchStatus(&restart); err != nil {
		t.Fatalf("restart: %v", err)
	}

	got, err := db.GetResearchStatus(ctx, "dep", "agent-1")
	if err != nil || got == nil {
		t.Fatalf("GetResearchStatus: err=%v got=%v", err, got)
	}
	if got.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2 after a restart of the same task id", got.Attempts)
	}
	if got.Status != ResearchStatusRunning {
		t.Errorf("Status = %q, want running", got.Status)
	}
	// Timestamps must be refreshed on the transition back to running, or the
	// startup reconciliation processStart guard would see the stale
	// started_at and misreport the live task as interrupted.
	if !got.StartedAt.Equal(restart.StartedAt) {
		t.Errorf("StartedAt = %v, want %v refreshed on restart", got.StartedAt, restart.StartedAt)
	}
	if !got.CreatedAt.Equal(restart.CreatedAt) {
		t.Errorf("CreatedAt = %v, want %v refreshed on restart", got.CreatedAt, restart.CreatedAt)
	}
	// A restart is a brand-new generation: the previous task's checkpoint
	// columns must be cleared, not inherited (stale artifacts/handoff would
	// be reported against the new running task). preset/tools are refreshed
	// from the new spawn's values.
	if got.HandoffPayload != "" || got.ArtifactRefs != "" {
		t.Errorf("checkpoint columns after restart = handoff=%q artifacts=%q, want cleared",
			got.HandoffPayload, got.ArtifactRefs)
	}
	if got.Preset != restart.Preset || got.Tools != restart.Tools {
		t.Errorf("preset/tools after restart = %q/%q, want the new spawn's %q/%q",
			got.Preset, got.Tools, restart.Preset, restart.Tools)
	}

	// A second terminal update must not inflate attempts again.
	terminal2 := *got
	terminal2.Status = ResearchStatusCompleted
	if err := db.UpsertResearchStatus(&terminal2); err != nil {
		t.Fatalf("second terminal: %v", err)
	}
	got2, _ := db.GetResearchStatus(ctx, "dep", "agent-1")
	if got2.Attempts != 2 {
		t.Errorf("Attempts = %d after terminal update, want it unchanged at 2", got2.Attempts)
	}
}

// TestResearchStatus_TerminalUpdateKeepsCheckpointFields verifies that a
// terminal upsert (which carries empty preset/tools/handoff on the struct)
// never wipes checkpoint columns written by the running insert.
func TestResearchStatus_TerminalUpdateKeepsCheckpointFields(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	start := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusRunning, Preset: "research",
		Tools:   `["web_fetch"]`,
		Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now,
	}
	if err := db.UpsertResearchStatus(start); err != nil {
		t.Fatalf("start: %v", err)
	}

	terminal := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusCompleted, Result: "done",
		Delivered: true,
		Gateway:   "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now, EndedAt: &now,
		// Preset/Tools intentionally empty.
	}
	if err := db.UpsertResearchStatus(terminal); err != nil {
		t.Fatalf("terminal: %v", err)
	}

	got, err := db.GetResearchStatus(ctx, "dep", "agent-1")
	if err != nil || got == nil {
		t.Fatalf("GetResearchStatus: err=%v got=%v", err, got)
	}
	if got.Preset != "research" {
		t.Errorf("Preset = %q, want it preserved as %q", got.Preset, "research")
	}
	if got.Tools != `["web_fetch"]` {
		t.Errorf("Tools = %q, want it preserved", got.Tools)
	}
}

// TestRecordResearchDelivery verifies the delivery write-back only touches
// the delivery columns of a row that is still "interrupted": a new spawn that
// reuses the id while the notification send blocks must not be clobbered.
func TestRecordResearchDelivery(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	processStart := now.Add(30 * time.Second)

	orphan := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusRunning, Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now,
	}
	if err := db.UpsertResearchStatus(orphan); err != nil {
		t.Fatalf("seed orphan: %v", err)
	}
	if _, err := db.ReconcileInterruptedResearch(ctx, processStart, processStart); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if err := db.RecordResearchDelivery(ctx, "dep", "agent-1", true, ""); err != nil {
		t.Fatalf("RecordResearchDelivery: %v", err)
	}
	got, err := db.GetResearchStatus(ctx, "dep", "agent-1")
	if err != nil || got == nil {
		t.Fatalf("GetResearchStatus: err=%v got=%v", err, got)
	}
	if !got.Delivered || got.DeliveryErr != "" {
		t.Errorf("Delivered = %v, DeliveryErr = %q, want true/empty", got.Delivered, got.DeliveryErr)
	}
	if got.Status != ResearchStatusInterrupted {
		t.Errorf("Status = %q, want interrupted (write-back must not change status)", got.Status)
	}

	// A new spawn reusing the id transitions the row back to running; the
	// delivery write-back must then be a no-op, not a clobber.
	restart := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusRunning, Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: processStart.Add(time.Hour), StartedAt: processStart.Add(time.Hour),
	}
	if err := db.UpsertResearchStatus(restart); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if err := db.RecordResearchDelivery(ctx, "dep", "agent-1", false, "gateway unreachable"); err != nil {
		t.Fatalf("RecordResearchDelivery on live row: %v", err)
	}
	live, err := db.GetResearchStatus(ctx, "dep", "agent-1")
	if err != nil || live == nil {
		t.Fatalf("GetResearchStatus live: err=%v got=%v", err, live)
	}
	if live.Status != ResearchStatusRunning {
		t.Errorf("live row status = %q, want running (write-back must be a no-op)", live.Status)
	}
	if live.Delivered || live.DeliveryErr != "" {
		t.Errorf("live row delivery = %v/%q, want untouched (false/empty)", live.Delivered, live.DeliveryErr)
	}
}

// TestReconcileInterruptedResearch verifies the startup reconciliation: rows
// left "running" by a dead previous process (started before process start)
// are marked interrupted with an honest result, rows started by the current
// process generation are left untouched, terminal rows are untouched, and
// the interrupted rows are returned for best-effort notification.
func TestReconcileInterruptedResearch(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	processStart := now.Add(30 * time.Second)

	running := &ResearchStatus{
		UserName: "dep", AgentID: "agent-1", Prompt: "p",
		Status: ResearchStatusRunning, Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now,
	}
	if err := db.UpsertResearchStatus(running); err != nil {
		t.Fatalf("seed running: %v", err)
	}
	// A row started after process start belongs to this process generation
	// (gateway messages may already be flowing while reconcile runs) and
	// must never be flipped to interrupted.
	live := &ResearchStatus{
		UserName: "dep", AgentID: "agent-3", Prompt: "p",
		Status: ResearchStatusRunning, Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: processStart.Add(time.Second), StartedAt: processStart.Add(time.Second),
	}
	if err := db.UpsertResearchStatus(live); err != nil {
		t.Fatalf("seed live: %v", err)
	}
	// A row started in the same wall-clock second as process start (crash-loop
	// restart) is still an orphan: started_at has second granularity, so the
	// inclusive comparison must flip it rather than strand it running forever.
	sameSecond := &ResearchStatus{
		UserName: "dep", AgentID: "agent-4", Prompt: "p",
		Status: ResearchStatusRunning, Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: processStart, StartedAt: processStart,
	}
	if err := db.UpsertResearchStatus(sameSecond); err != nil {
		t.Fatalf("seed same-second row: %v", err)
	}
	completed := &ResearchStatus{
		UserName: "dep", AgentID: "agent-2", Prompt: "p",
		Status: ResearchStatusCompleted, Result: "done",
		Gateway: "telegram", ChatID: "chat-1",
		CreatedAt: now, StartedAt: now, EndedAt: &now,
	}
	if err := db.UpsertResearchStatus(completed); err != nil {
		t.Fatalf("seed completed: %v", err)
	}

	got, err := db.ReconcileInterruptedResearch(ctx, processStart, processStart)
	if err != nil {
		t.Fatalf("ReconcileInterruptedResearch: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("returned %d rows, want the 2 orphaned running tasks (agent-1, agent-4)", len(got))
	}
	byAgent := map[string]*ResearchStatus{}
	for _, r := range got {
		byAgent[r.AgentID] = r
	}
	orphan := byAgent["agent-1"]
	if orphan == nil || orphan.Status != ResearchStatusInterrupted {
		t.Errorf("agent-1 not interrupted: %+v", orphan)
	}
	sameSecondGot := byAgent["agent-4"]
	if sameSecondGot == nil || sameSecondGot.Status != ResearchStatusInterrupted {
		t.Errorf("agent-4 (same-second restart) not interrupted: %+v", sameSecondGot)
	}
	if orphan != nil {
		if orphan.Result == "" || orphan.Deliverable == "" {
			t.Errorf("interrupted row must carry an honest result/deliverable, got %+v", orphan)
		}
		// The user-facing deliverable must match the agent path's formatting
		// for interrupted tasks, not the raw internal text.
		if orphan.Deliverable != "⚠️ "+orphan.Result {
			t.Errorf("Deliverable = %q, want the agent-path formatted %q", orphan.Deliverable, "⚠️ "+orphan.Result)
		}
		if orphan.EndedAt == nil {
			t.Error("interrupted row must have EndedAt set")
		}
	}

	// The terminal row must be untouched.
	second, err := db.GetResearchStatus(ctx, "dep", "agent-2")
	if err != nil || second == nil {
		t.Fatalf("GetResearchStatus agent-2: err=%v", err)
	}
	if second.Status != ResearchStatusCompleted {
		t.Errorf("agent-2 status = %q, want completed (untouched)", second.Status)
	}

	// The current-generation running row must still be running.
	liveAfter, err := db.GetResearchStatus(ctx, "dep", "agent-3")
	if err != nil || liveAfter == nil {
		t.Fatalf("GetResearchStatus agent-3: err=%v", err)
	}
	if liveAfter.Status != ResearchStatusRunning {
		t.Errorf("agent-3 status = %q, want running (current-generation rows must not be reconciled)", liveAfter.Status)
	}

	// A second reconcile is a no-op for the orphan; only the live row remains.
	again, err := db.ReconcileInterruptedResearch(ctx, processStart.Add(2*time.Minute), processStart)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("second reconcile returned %d rows, want 0", len(again))
	}
}
