package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// waitForWsHandlerExit polls the server's client registry until no live
// handler goroutine remains for userName. The chat handler outlives the
// client-side Close by a goroutine scheduling hop; without this sync point,
// its post-upgrade work (sandbox-root creation, DB reads/writes) races the
// test cleanup that removes the TempDir and DB backing it — surfacing as
// "directory not empty" RemoveAll failures or "database is closed" errors.
// Shared with origin_policy_test.go, which dials the same endpoint.
func waitForWsHandlerExit(t *testing.T, deps *joinSecurityDeps, userName string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		deps.s.clientsMu.RLock()
		live := 0
		for _, c := range deps.s.clients {
			if c.userName == userName {
				live++
			}
		}
		deps.s.clientsMu.RUnlock()
		if live == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ws handler for %s still running 5s after close", userName)
}

// wsChatConnect dials /api/chat as the given session user and waits for the
// server-side registration pong before returning the live connection.
func wsChatConnect(t *testing.T, ts *httptest.Server, deps *joinSecurityDeps, userName string) *websocket.Conn {
	t.Helper()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	u.Scheme = "ws"
	u.Path = "/api/chat"
	sess, err := deps.sessions.Create(context.Background(), userName, "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create(%s): %v", userName, err)
	}
	conn, _, err := websocket.DefaultDialer.Dial(u.String(), http.Header{"Cookie": []string{"famclaw_session=" + sess}})
	if err != nil {
		t.Fatalf("dial %s: %v", userName, err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("%s: write deadline: %v", userName, err)
	}
	if err := conn.WriteJSON(map[string]string{"type": "ping"}); err != nil {
		t.Fatalf("%s: ping: %v", userName, err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("%s: read deadline: %v", userName, err)
	}
	for i := 0; i < 10; i++ {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("%s: waiting for pong: %v", userName, err)
		}
		var msg struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("%s: pong frame: %v", userName, err)
		}
		if msg.Type == "pong" {
			return conn
		}
	}
	t.Fatalf("%s: no pong within 10 frames", userName)
	return nil
}

// wsChatSend sends a chat frame and waits for the terminal frame
// (message/error/done). The LLM endpoint in this harness is unreachable, so
// the terminal frame is normally an "error" — either way the user message
// has already been persisted by the time the frame arrives.
func wsChatSend(t *testing.T, conn *websocket.Conn, text string) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("write deadline: %v", err)
	}
	if err := conn.WriteJSON(WsMessage{Type: "chat", Payload: json.RawMessage(payload)}); err != nil {
		t.Fatalf("write chat: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	for i := 0; i < 200; i++ {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for terminal frame: %v", err)
		}
		var msg struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "message", "error", "done":
			return
		}
	}
	t.Fatal("no terminal frame within 200 frames")
}

// waitForUserMessage polls the DB until the user's message row exists
// (SaveMessage runs before the LLM call, so this is the stable sync point).
func waitForUserMessage(t *testing.T, deps *joinSecurityDeps, userName, content string) string {
	t.Helper()
	ctx := context.Background()
	var lastErr error
	for i := 0; i < 100; i++ {
		convID, _, hasLast, err := deps.db.LastMessage(ctx, userName, "web")
		if err == nil && hasLast {
			msgs, histErr := deps.db.GetConversationHistory(convID, 50)
			if histErr == nil {
				for _, m := range msgs {
					if m.Role == "user" && m.Content == content {
						return convID
					}
				}
			}
		}
		lastErr = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("user message %q for %s not persisted (last err: %v)", content, userName, lastErr)
	return ""
}

// TestWebChatConversationIDStability pins the web chat conversation identity
// contract (t_13012e07 criterion 1): a reconnect (page refresh, new tab,
// dropped socket) must continue the same idle-window conversation, so the
// model's history — and any cross-turn mutation receipts keyed on the
// conversation — survive the reconnect. The gateway router already applies
// the idle-gap rule; the web surface must do the same.
func TestWebChatConversationIDStability(t *testing.T) {
	cases := []struct {
		name         string
		backdateUser bool // simulate the idle window expiring between connections
		wantSameConv bool
	}{
		{
			name:         "reconnect within idle window continues conversation",
			backdateUser: false,
			wantSameConv: true,
		},
		{
			name:         "reconnect after idle gap starts a new conversation",
			backdateUser: true,
			wantSameConv: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, deps := newJoinSecurityServer(t, "")
			ctx := context.Background()

			// Connection 1: emma sends a message; capture the convID it lands on.
			c1 := wsChatConnect(t, ts, deps, "emma")
			wsChatSend(t, c1, "hello from connection one")
			convID1 := waitForUserMessage(t, deps, "emma", "hello from connection one")
			if convID1 == "" {
				t.Fatal("connection 1 produced no conversation ID")
			}
			c1.Close()
			waitForWsHandlerExit(t, deps, "emma")

			// Cross a second boundary: the cold-start conversation seed is
			// second-precision (RFC3339), so two connections inside the same
			// second would coincidentally share an ID and mask a fork.
			time.Sleep(1100 * time.Millisecond)

			// Simulate the conversation going idle past the 6h window.
			if tc.backdateUser {
				if _, err := deps.db.SQL().ExecContext(ctx,
					`UPDATE messages SET created_at = datetime('now', '-7 hours') WHERE role = 'user'`); err != nil {
					t.Fatalf("backdate: %v", err)
				}
			}

			// Connection 2: same user, fresh socket — the refresh case.
			c2 := wsChatConnect(t, ts, deps, "emma")
			wsChatSend(t, c2, "hello from connection two")
			convID2 := waitForUserMessage(t, deps, "emma", "hello from connection two")
			c2.Close()
			waitForWsHandlerExit(t, deps, "emma")

			if tc.wantSameConv && convID2 != convID1 {
				t.Errorf("reconnect forked the conversation: convID %q != %q — web chat must apply the gateway router's idle-gap rule so history and cross-turn receipts survive refreshes", convID2, convID1)
			}
			if !tc.wantSameConv && convID2 == convID1 {
				t.Errorf("idle gap did not start a new conversation: both messages on %q", convID2)
			}

			// The conversation identity must also decide history visibility:
			// a continued conversation shows both messages together.
			hist, err := deps.db.GetConversationHistory(convID1, 20)
			if err != nil {
				t.Fatalf("GetConversationHistory: %v", err)
			}
			sawFirst, sawSecond := false, false
			for _, m := range hist {
				if m.Role != "user" {
					continue
				}
				if m.Content == "hello from connection one" {
					sawFirst = true
				}
				if m.Content == "hello from connection two" {
					sawSecond = true
				}
			}
			if tc.wantSameConv && !(sawFirst && sawSecond) {
				var contents []string
				for _, m := range hist {
					contents = append(contents, m.Role+": "+m.Content)
				}
				t.Errorf("continued conversation lost a message: history=%s", strings.Join(contents, " | "))
			}
			if !tc.wantSameConv && sawSecond {
				t.Errorf("idle-gap message leaked into the old conversation %q", convID1)
			}
		})
	}
}

// TestWebChatIdleGapOnOpenSocket verifies the idle-gap rule applies WITHIN
// one long-lived socket, exactly as the gateway router applies it per
// inbound message: a tab left open across ConversationIdleTimeout must not
// keep appending to the conversation minted at connect time.
func TestWebChatIdleGapOnOpenSocket(t *testing.T) {
	ts, deps := newJoinSecurityServer(t, "")
	ctx := context.Background()

	conn := wsChatConnect(t, ts, deps, "emma")
	defer func() {
		conn.Close()
		waitForWsHandlerExit(t, deps, "emma")
	}()

	wsChatSend(t, conn, "before the idle boundary")
	convID1 := waitForUserMessage(t, deps, "emma", "before the idle boundary")
	if convID1 == "" {
		t.Fatal("first message produced no conversation ID")
	}

	// Cross a second boundary AND push the stored message past the 6h idle
	// window, then send again on the SAME socket.
	time.Sleep(1100 * time.Millisecond)
	if _, err := deps.db.SQL().ExecContext(ctx,
		`UPDATE messages SET created_at = datetime('now', '-7 hours') WHERE role = 'user'`); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	wsChatSend(t, conn, "after the idle boundary")
	convID2 := waitForUserMessage(t, deps, "emma", "after the idle boundary")

	if convID2 == convID1 {
		t.Fatalf("open socket appended to the stale conversation %q across the idle boundary — the idle-gap rule must be recomputed per inbound frame", convID1)
	}
	hist, err := deps.db.GetConversationHistory(convID1, 20)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	for _, m := range hist {
		if m.Role == "user" && m.Content == "after the idle boundary" {
			t.Fatalf("post-gap message leaked into the stale conversation %q", convID1)
		}
	}
}

// TestWebChatConversationPerUserIsolation verifies that two web users'
// chat conversations stay separate: olivia's messages must not land in
// emma's conversation (and vice versa).
func TestWebChatConversationPerUserIsolation(t *testing.T) {
	ts, deps := newJoinSecurityServer(t, "")

	emma := wsChatConnect(t, ts, deps, "emma")
	wsChatSend(t, emma, "emma private note")
	emmaConv := waitForUserMessage(t, deps, "emma", "emma private note")
	emma.Close()
	waitForWsHandlerExit(t, deps, "emma")

	olivia := wsChatConnect(t, ts, deps, "olivia")
	wsChatSend(t, olivia, "olivia private note")
	oliviaConv := waitForUserMessage(t, deps, "olivia", "olivia private note")
	olivia.Close()
	waitForWsHandlerExit(t, deps, "olivia")

	if oliviaConv == emmaConv {
		t.Fatalf("cross-user conversation leak: both users share conv %q", emmaConv)
	}
	hist, err := deps.db.GetConversationHistory(oliviaConv, 20)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	for _, m := range hist {
		if strings.Contains(m.Content, "emma private note") {
			t.Fatalf("emma's message visible in olivia's conversation: %+v", m)
		}
	}
}
