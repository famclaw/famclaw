package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
)

// docTestServer stands up a fake Telegram Bot API serving one update that
// carries a document (doc == nil serves a text-only update) plus the
// getFile/file-download endpoints the bot calls for it. caption, when
// non-empty, is attached to the message as Telegram attaches media
// captions (message.caption, not message.text).
func docTestServer(t *testing.T, chatType string, caption string, doc map[string]any, fileData []byte) *httptest.Server {
	t.Helper()
	updateCallCount := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/getUpdates"):
			updateCallCount++
			if updateCallCount == 1 {
				msg := map[string]any{
					"chat": map[string]any{"id": 100, "type": chatType},
					"from": map[string]any{"id": 42, "first_name": "John"},
				}
				if caption != "" {
					msg["caption"] = caption
				}
				if doc != nil {
					msg["document"] = doc
				}
				json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"result": []map[string]any{
						{"update_id": 1, "message": msg},
					},
				})
			} else {
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []any{}})
			}
		case strings.Contains(path, "/getFile"):
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"result": map[string]any{
					"file_id":   doc["file_id"],
					"file_path": "documents/file_1.md",
					"file_size": len(fileData),
				},
			})
		case strings.Contains(path, "/file/bot"):
			w.Write(fileData)
		case strings.Contains(path, "/sendChatAction"), strings.Contains(path, "/sendMessage"):
			fmt.Fprint(w, `{"ok":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// runDocumentUpdate processes one inbound update through the polling loop
// and returns the message the agent handler received.
func runDocumentUpdate(t *testing.T, bot *Bot) gateway.Message {
	t.Helper()
	var captured gateway.Message
	called := false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := func(_ context.Context, msg gateway.Message) gateway.Reply {
		captured = msg
		called = true
		cancel()
		return gateway.Reply{Text: "ok", PolicyAction: "allow"}
	}
	done := make(chan struct{})
	go func() {
		_ = bot.Start(ctx, handler)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for bot to process document update")
	}
	if !called {
		t.Fatal("handler was never called")
	}
	return captured
}

func TestTelegramDocumentAttachment(t *testing.T) {
	tests := []struct {
		name         string
		chatType     string
		doc          map[string]any
		sandboxScope string // "" means no sandbox configured (plain New)
		wantSaved    string // path of the saved file relative to base, "" = nothing saved
		wantNoteHave string // substring the message text must contain ("" = no note expected)
	}{
		{
			name:         "document is saved to the conversation partition and noted",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_name": "report.md", "file_size": 16, "mime_type": "text/markdown"},
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "report.md"),
			wantNoteHave: "Saved attachment: report.md",
		},
		{
			name:         "global scope saves at the sandbox base root",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_name": "report.md", "file_size": 16},
			sandboxScope: "global",
			wantSaved:    "report.md",
			wantNoteHave: "Saved attachment: report.md",
		},
		{
			name:         "group message saves under the group partition",
			chatType:     "supergroup",
			doc:          map[string]any{"file_id": "f1", "file_name": "report.md", "file_size": 16},
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "100", "report.md"),
			wantNoteHave: "Saved attachment: report.md",
		},
		{
			name:         "document above the size cap is skipped with an honest note",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_name": "big.bin", "file_size": maxDocumentBytes + 1},
			sandboxScope: "conversation",
			wantSaved:    "",
			wantNoteHave: "exceeds the 25 MB limit",
		},
		{
			name:         "missing file_name falls back to unique ID plus MIME extension",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_unique_id": "AgAC1", "file_size": 16, "mime_type": "text/markdown"},
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "attachment-AgAC1.md"),
			wantNoteHave: "Saved attachment: attachment-AgAC1.md",
		},
		{
			name:         "traversal filename is reduced to its base component",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_name": "../../evil.md", "file_size": 16},
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "evil.md"),
			wantNoteHave: "Saved attachment: evil.md",
		},
		{
			name:         "no sandbox configured: document is not saved, honest rejection note instead",
			chatType:     "private",
			doc:          map[string]any{"file_id": "f1", "file_name": "report.md", "file_size": 16},
			sandboxScope: "",
			wantSaved:    "",
			wantNoteHave: "no file sandbox is configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fileData := []byte("document-payload")
			server := docTestServer(t, tt.chatType, "", tt.doc, fileData)
			defer server.Close()

			base := t.TempDir()
			var bot *Bot
			if tt.sandboxScope == "" {
				bot = NewWithEndpoint("test-token", server.URL)
			} else {
				bot = NewWithSandbox("test-token", base, tt.sandboxScope)
				bot.endpoint = server.URL
			}

			captured := runDocumentUpdate(t, bot)

			if tt.wantSaved == "" {
				var saved []string
				err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						saved = append(saved, path)
					}
					return err
				})
				if err != nil {
					t.Fatalf("walking sandbox base: %v", err)
				}
				if len(saved) != 0 {
					t.Fatalf("expected nothing saved under %s, found %v", base, saved)
				}
			} else {
				got, err := os.ReadFile(filepath.Join(base, tt.wantSaved))
				if err != nil {
					t.Fatalf("saved file %q not found: %v", tt.wantSaved, err)
				}
				if string(got) != string(fileData) {
					t.Errorf("file content = %q, want %q", got, fileData)
				}
			}

			if tt.wantNoteHave != "" && !strings.Contains(captured.Text, tt.wantNoteHave) {
				t.Errorf("message text = %q, want it to contain %q", captured.Text, tt.wantNoteHave)
			}
			if tt.wantNoteHave == "" && (strings.Contains(captured.Text, "Saved attachment:") || strings.Contains(captured.Text, "could not be")) {
				t.Errorf("message text = %q, want no attachment note", captured.Text)
			}
			// A document-only message must never become an empty turn:
			// ingestDocument owes the message text some note whenever a
			// document was received (saved or honestly rejected).
			if tt.doc != nil && captured.Text == "" {
				t.Errorf("message text is empty; a received document must yield a note")
			}
		})
	}
}

// TestTelegramDocumentNoteOnlyText verifies the exact note text appended
// for a document-only message (no caption) and that the saved file is
// readable at the path the note names.
func TestTelegramDocumentNoteOnlyText(t *testing.T) {
	fileData := []byte("chapter-notes")
	server := docTestServer(t, "private", "", map[string]any{"file_id": "f1", "file_name": "notes.md", "file_size": len(fileData)}, fileData)
	defer server.Close()

	base := t.TempDir()
	bot := NewWithSandbox("test-token", base, "conversation")
	bot.endpoint = server.URL

	captured := runDocumentUpdate(t, bot)
	if captured.Text != "Saved attachment: notes.md" {
		t.Errorf("text = %q, want %q", captured.Text, "Saved attachment: notes.md")
	}
	got, err := os.ReadFile(filepath.Join(base, "conversations", "telegram", "42", "notes.md"))
	if err != nil {
		t.Fatalf("reading saved file: %v", err)
	}
	if string(got) != string(fileData) {
		t.Errorf("file content = %q, want %q", got, fileData)
	}
}

// TestTelegramDocumentCaptionPreserved verifies that a document's caption
// (Telegram delivers it in message.caption, not message.text) reaches the
// agent message alongside the saved-attachment note instead of being
// silently dropped.
func TestTelegramDocumentCaptionPreserved(t *testing.T) {
	fileData := []byte("chapter-notes")
	server := docTestServer(t, "private", "summarize this file", map[string]any{"file_id": "f1", "file_name": "notes.md", "file_size": len(fileData)}, fileData)
	defer server.Close()

	base := t.TempDir()
	bot := NewWithSandbox("test-token", base, "conversation")
	bot.endpoint = server.URL

	captured := runDocumentUpdate(t, bot)
	if !strings.Contains(captured.Text, "summarize this file") {
		t.Errorf("text = %q, want it to contain the caption %q", captured.Text, "summarize this file")
	}
	if !strings.Contains(captured.Text, "Saved attachment: notes.md") {
		t.Errorf("text = %q, want it to contain the saved-attachment note", captured.Text)
	}
	if _, err := os.Stat(filepath.Join(base, "conversations", "telegram", "42", "notes.md")); err != nil {
		t.Fatalf("saved file not found: %v", err)
	}
}

func TestDocumentFileNameOrFallback(t *testing.T) {
	tests := []struct {
		name string
		doc  tgDocument
		want string
	}{
		{name: "reported file_name wins", doc: tgDocument{FileID: "f", FileName: "report.md"}, want: "report.md"},
		{name: "unique ID plus MIME extension", doc: tgDocument{FileID: "f", FileUniqueID: "AgAC1", MimeType: "text/markdown"}, want: "attachment-AgAC1.md"},
		{name: "unique ID only", doc: tgDocument{FileID: "f", FileUniqueID: "AgAC1"}, want: "attachment-AgAC1"},
		{name: "no identifiers", doc: tgDocument{FileID: "f"}, want: "attachment"},
		{name: "unknown MIME has no extension", doc: tgDocument{FileID: "f", FileUniqueID: "U1", MimeType: "application/x-weird"}, want: "attachment-U1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.doc.fileNameOrFallback(); got != tt.want {
				t.Errorf("fileNameOrFallback() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDownloadFileEnforcesMaxSize verifies the streaming size bound: with
// maxSize > 0 the response is capped (oversized bodies abort with an error
// instead of being fully buffered), and maxSize <= 0 keeps unlimited reads.
func TestDownloadFileEnforcesMaxSize(t *testing.T) {
	tests := []struct {
		name       string
		bodySize   int
		maxSize    int64
		wantErr    bool
		wantErrSub string
		wantLen    int
	}{
		{name: "body within cap", bodySize: 100, maxSize: 100, wantLen: 100},
		{name: "body over cap aborts early", bodySize: 200, maxSize: 100, wantErr: true, wantErrSub: "exceeds"},
		{name: "unlimited when maxSize is zero", bodySize: 200, maxSize: 0, wantLen: 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := make([]byte, tt.bodySize)
			for i := range body {
				body[i] = 'x'
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(body)
			}))
			defer srv.Close()

			bot := NewWithEndpoint("tok", srv.URL)
			data, err := bot.downloadFile(context.Background(), "documents/f.md", tt.maxSize)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("downloadFile() error = nil, want error mentioning %q", tt.wantErrSub)
				}
				if !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Errorf("downloadFile() error = %v, want it to mention %q", err, tt.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("downloadFile() unexpected error: %v", err)
			}
			if len(data) != tt.wantLen {
				t.Errorf("downloadFile() len = %d, want %d", len(data), tt.wantLen)
			}
		})
	}
}
