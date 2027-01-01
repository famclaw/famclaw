package telegram

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/gateway"
)

// photoTestServer stands up a fake Telegram Bot API serving one update that
// carries a photo plus the getFile/file-download endpoints the bot calls for
// it. caption, when non-empty, is attached as a media caption (message.
// caption, not message.text). filePath is the file_path the fake getFile
// reports — its base component becomes the suggested sandbox filename.
func photoTestServer(t *testing.T, chatType string, caption string, fileData []byte, filePath string) *httptest.Server {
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
					"photo": []map[string]any{
						{"file_id": "p1", "file_unique_id": "PU1", "width": 640, "height": 480, "file_size": len(fileData)},
					},
				}
				if caption != "" {
					msg["caption"] = caption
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
					"file_id":   "p1",
					"file_path": filePath,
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

// TestTelegramPhotoAttachment pins the inbound photo persistence contract:
// a validated photo must ALSO land in the same per-conversation partition
// the agent's file_* tools are confined to — so image-editing and video
// tools can receive it via the "Saved attachment: X" path — while the base64
// vision attachment keeps being forwarded unchanged. Sandbox failures must
// never drop the vision attachment.
//
// The fixture bytes are deliberately undecodable: imageutil passes them
// through unchanged, so the saved file and the forwarded vision attachment
// are byte-identical to the fixture.
func TestTelegramPhotoAttachment(t *testing.T) {
	photoData := []byte("fake-jpeg-bytes")

	tests := []struct {
		name         string
		chatType     string
		caption      string
		filePath     string // file_path the fake getFile reports
		sandboxScope string // "" means no sandbox configured (plain endpoint bot)
		breakSandbox bool   // point the sandbox root at an unwritable file
		// wantSaved lists the path of the saved file relative to the sandbox
		// base root; "" means nothing may be saved.
		wantSaved    string
		wantNoteHave string // substring the message text must contain ("" = no note expected)
	}{
		{
			name:         "photo is saved to the conversation partition and noted",
			chatType:     "private",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "file_9.jpg"),
			wantNoteHave: "Saved attachment: file_9.jpg",
		},
		{
			name:         "global scope saves at the sandbox base root",
			chatType:     "private",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "global",
			wantSaved:    "file_9.jpg",
			wantNoteHave: "Saved attachment: file_9.jpg",
		},
		{
			name:         "group message saves under the group partition",
			chatType:     "supergroup",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "100", "file_9.jpg"),
			wantNoteHave: "Saved attachment: file_9.jpg",
		},
		{
			name:         "caption and saved-photo note coexist",
			chatType:     "private",
			caption:      "make this a sticker",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "file_9.jpg"),
			wantNoteHave: "Saved attachment: file_9.jpg",
		},
		{
			name:         "file path without extension derives a safe MIME-based name",
			chatType:     "private",
			filePath:     "photos/file_9",
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "image.jpg"),
			wantNoteHave: "Saved attachment: image.jpg",
		},
		{
			name:         "mismatched extension never lands as-is: .html derives a safe name",
			chatType:     "private",
			filePath:     "photos/payload.html",
			sandboxScope: "conversation",
			wantSaved:    filepath.Join("conversations", "telegram", "42", "image.jpg"),
			wantNoteHave: "Saved attachment: image.jpg",
		},
		{
			name:         "no sandbox configured: photo is forwarded as vision only",
			chatType:     "private",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "",
			wantSaved:    "",
			wantNoteHave: "",
		},
		{
			name:         "sandbox write failure still forwards the vision attachment",
			chatType:     "private",
			filePath:     "photos/file_9.jpg",
			sandboxScope: "conversation",
			breakSandbox: true,
			wantSaved:    "",
			wantNoteHave: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := photoTestServer(t, tt.chatType, tt.caption, photoData, tt.filePath)
			defer server.Close()

			base := t.TempDir()
			var bot *Bot
			if tt.sandboxScope == "" {
				bot = NewWithEndpoint("test-token", server.URL)
			} else {
				bot = NewWithSandbox("test-token", base, tt.sandboxScope)
				bot.endpoint = server.URL
				if tt.breakSandbox {
					// A regular file where the sandbox tree would be
					// created makes every directory creation inside
					// WriteAttachment fail, simulating an unwritable
					// sandbox. It lives outside the walked base so the
					// "nothing saved" check stays clean.
					other := t.TempDir()
					blocker := filepath.Join(other, "blocked")
					if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
						t.Fatalf("writing blocker: %v", err)
					}
					bot.sandboxRoot = blocker
				}
			}

			captured := runDocumentUpdate(t, bot)

			// Vision forwarding is unchanged: exactly one image attachment
			// carrying the fixture bytes, regardless of the sandbox outcome.
			if len(captured.Attachments) != 1 {
				t.Fatalf("attachments = %d, want 1 (vision forwarding must survive the sandbox save)", len(captured.Attachments))
			}
			att := captured.Attachments[0]
			if att.Type != "image" {
				t.Errorf("attachment type = %q, want image", att.Type)
			}
			decoded, err := base64.StdEncoding.DecodeString(att.Data)
			if err != nil {
				t.Fatalf("decoding image base64: %v", err)
			}
			if string(decoded) != string(photoData) {
				t.Errorf("vision attachment = %q, want %q", decoded, photoData)
			}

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
					t.Fatalf("saved photo %q not found: %v", tt.wantSaved, err)
				}
				if string(got) != string(photoData) {
					t.Errorf("saved photo = %q, want %q (the forwarded vision bytes)", got, photoData)
				}
			}

			if tt.wantNoteHave != "" && !strings.Contains(captured.Text, tt.wantNoteHave) {
				t.Errorf("message text = %q, want it to contain %q", captured.Text, tt.wantNoteHave)
			}
			if tt.wantNoteHave == "" && strings.Contains(captured.Text, "Saved attachment:") {
				t.Errorf("message text = %q, want no attachment note", captured.Text)
			}
			if tt.caption != "" && !strings.Contains(captured.Text, tt.caption) {
				t.Errorf("message text = %q, want it to contain the caption %q", captured.Text, tt.caption)
			}
			// A photo-only message must never become an empty turn once a
			// sandbox save succeeded: the note is what carries the file
			// reference into the agent message.
			if tt.wantSaved != "" && captured.Text == "" {
				t.Errorf("message text is empty; a saved photo must yield a note")
			}
		})
	}
}

// TestIngestPhotoDirect exercises the photo persistence helper: collision
// safety, names derived from the MIME type when Telegram's file path
// carries none, and the honest no-op conditions (no photo forwarded, no
// sandbox configured).
func TestIngestPhotoDirect(t *testing.T) {
	base := t.TempDir()
	bot := NewWithSandbox("test-token", base, "conversation")
	msgCtx := gateway.MsgContext{Gateway: "telegram", ExternalID: "42"}
	data := []byte("jpeg-bytes")

	// Collision-safe: the same name twice yields two distinct files.
	note1 := bot.ingestPhoto(msgCtx, data, "image/jpeg", "photo.jpg")
	note2 := bot.ingestPhoto(msgCtx, data, "image/jpeg", "photo.jpg")
	if note1 != "Saved attachment: photo.jpg" {
		t.Errorf("first note = %q, want %q", note1, "Saved attachment: photo.jpg")
	}
	if note2 != "Saved attachment: photo-1.jpg" {
		t.Errorf("second note = %q, want %q", note2, "Saved attachment: photo-1.jpg")
	}
	for _, name := range []string{"photo.jpg", "photo-1.jpg"} {
		if _, err := os.Stat(filepath.Join(base, "conversations", "telegram", "42", name)); err != nil {
			t.Errorf("saved photo %q not found: %v", name, err)
		}
	}

	// Derived names when the file path carried none: extension from the MIME.
	if note := bot.ingestPhoto(msgCtx, data, "image/png", ""); note != "Saved attachment: image.png" {
		t.Errorf("derived png note = %q, want %q", note, "Saved attachment: image.png")
	}
	if note := bot.ingestPhoto(msgCtx, data, "image/jpeg", ""); note != "Saved attachment: image.jpg" {
		t.Errorf("derived jpeg note = %q, want %q", note, "Saved attachment: image.jpg")
	}
	// Unknown MIME falls back to .jpg (and collides with the derived image.jpg).
	if note := bot.ingestPhoto(msgCtx, data, "image/x-weird", ""); note != "Saved attachment: image-1.jpg" {
		t.Errorf("fallback note = %q, want %q", note, "Saved attachment: image-1.jpg")
	}

	// No photo forwarded or no sandbox: honest no-op.
	if note := bot.ingestPhoto(msgCtx, nil, "image/jpeg", "photo.jpg"); note != "" {
		t.Errorf("empty-data note = %q, want empty", note)
	}
	unsandboxed := NewWithEndpoint("test-token", "http://127.0.0.1:0")
	if note := unsandboxed.ingestPhoto(msgCtx, data, "image/jpeg", "photo.jpg"); note != "" {
		t.Errorf("no-sandbox note = %q, want empty", note)
	}
}

// TestPhotoExtensionForMIME covers the extension mapping behind derived
// photo names, including the .jpg fallback for unknown types.
func TestPhotoExtensionForMIME(t *testing.T) {
	tests := []struct {
		mime string
		want string
	}{
		{"image/jpeg", ".jpg"},
		{"image/png", ".png"},
		{"image/webp", ".jpg"}, // unknown to the document table: fallback
		{"", ".jpg"},
	}
	for _, tt := range tests {
		t.Run(tt.mime, func(t *testing.T) {
			if got := photoExtensionForMIME(tt.mime); got != tt.want {
				t.Errorf("photoExtensionForMIME(%q) = %q, want %q", tt.mime, got, tt.want)
			}
		})
	}
}

// TestIngestPhotoMismatchedExtensionNeverWritten is a regression test for the
// review finding that a file path carrying a dangerous extension (payload.html,
// payload.sh, payload.exe) could be persisted into the sandbox with an
// extension that lies about its image content — which the agent's file_* tools
// and downstream consumers trust by extension. The saved name must derive from
// the validated MIME type instead, so the dangerous extension is never written
// even though the photo bytes are still persisted under a safe name.
func TestIngestPhotoMismatchedExtensionNeverWritten(t *testing.T) {
	msgCtx := gateway.MsgContext{Gateway: "telegram", ExternalID: "42"}
	data := []byte("jpeg-bytes")
	dmPath := filepath.Join("conversations", "telegram", "42")

	for _, ext := range []string{".html", ".htm", ".sh", ".exe", ".bat", ".js"} {
		t.Run(ext, func(t *testing.T) {
			base := t.TempDir()
			bot := NewWithSandbox("test-token", base, "conversation")

			note := bot.ingestPhoto(msgCtx, data, "image/jpeg", "payload"+ext)
			if note != "Saved attachment: image.jpg" {
				t.Fatalf("note = %q, want %q (safe derived name)", note, "Saved attachment: image.jpg")
			}
			saved, err := os.ReadFile(filepath.Join(base, dmPath, "image.jpg"))
			if err != nil {
				t.Fatalf("safe derived name must be written: %v", err)
			}
			if string(saved) != string(data) {
				t.Errorf("saved photo = %q, want %q", saved, data)
			}

			var written []string
			err = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					written = append(written, d.Name())
				}
				return err
			})
			if err != nil {
				t.Fatalf("walking sandbox: %v", err)
			}
			for _, name := range written {
				if got := filepath.Ext(name); got == ext {
					t.Errorf("dangerous extension %q must never be written (found %q)", ext, name)
				}
			}
		})
	}
}
