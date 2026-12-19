package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/stretchr/testify/assert"
)

// capturedDocument is one sendDocument call as the fake Bot API saw it.
type capturedDocument struct {
	chatID     string
	filename   string
	content    []byte
	caption    string
	hasCaption bool
}

// newSendFileTestServer returns a Bot pointed at an httptest server that
// captures sendDocument multipart forms and always answers ok:true.
func newSendFileTestServer(t *testing.T, mu *sync.Mutex, captures *[]capturedDocument) *Bot {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, "multipart parse: "+err.Error(), http.StatusBadRequest)
			return
		}
		cap := capturedDocument{}
		if v := r.MultipartForm.Value["chat_id"]; len(v) == 1 {
			cap.chatID = v[0]
		}
		if v := r.MultipartForm.Value["caption"]; len(v) == 1 {
			cap.caption = v[0]
			cap.hasCaption = true
		}
		if fh := r.MultipartForm.File["document"]; len(fh) == 1 {
			cap.filename = fh[0].Filename
			if f, err := fh[0].Open(); err == nil {
				cap.content, _ = io.ReadAll(f)
				_ = f.Close()
			}
		}
		mu.Lock()
		*captures = append(*captures, cap)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	t.Cleanup(server.Close)
	return &Bot{token: "test-token", endpoint: server.URL, client: server.Client()}
}

// TestSendFile is the regression test for file delivery on Telegram: the
// outbound path must upload the attachment via sendDocument to the
// requester's current conversation — the group chat when GroupID is set, the
// user's chat otherwise — with the file bytes, filename, and caption intact,
// and must fail cleanly (before any HTTP call) on invalid input.
func TestSendFile(t *testing.T) {
	fileBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}

	tests := []struct {
		name       string
		dest       gateway.OutboundDestination
		file       gateway.OutboundFile
		caption    string
		wantErr    string
		wantNoHTTP bool
		check      func(t *testing.T, cap capturedDocument)
	}{
		{
			name:    "dm upload carries chat_id, filename, bytes, and caption",
			dest:    gateway.OutboundDestination{ExternalID: "42"},
			file:    gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			caption: "here is your dinosaur",
			check: func(t *testing.T, cap capturedDocument) {
				assert.Equal(t, "42", cap.chatID)
				assert.Equal(t, "dino.png", cap.filename)
				assert.Equal(t, fileBytes, cap.content)
				assert.True(t, cap.hasCaption)
				assert.Equal(t, "here is your dinosaur", cap.caption)
			},
		},
		{
			name:    "group chat posts to the group chat id",
			dest:    gateway.OutboundDestination{ExternalID: "42", GroupID: "-100123"},
			file:    gateway.OutboundFile{Name: "report.md", Data: []byte("# report")},
			caption: "the report you asked for",
			check: func(t *testing.T, cap capturedDocument) {
				assert.Equal(t, "-100123", cap.chatID)
				assert.Equal(t, "report.md", cap.filename)
				assert.Equal(t, []byte("# report"), cap.content)
				assert.True(t, cap.hasCaption)
				assert.Equal(t, "the report you asked for", cap.caption)
			},
		},
		{
			name: "empty caption is omitted from the form",
			dest: gateway.OutboundDestination{ExternalID: "42"},
			file: gateway.OutboundFile{Name: "notes.txt", Data: []byte("hi")},
			check: func(t *testing.T, cap capturedDocument) {
				assert.Equal(t, "42", cap.chatID)
				assert.False(t, cap.hasCaption, "caption field must be absent when empty")
			},
		},
		{
			name: "path components are stripped to the basename",
			dest: gateway.OutboundDestination{ExternalID: "42"},
			file: gateway.OutboundFile{Name: "docs/report.md", Data: []byte("# report")},
			check: func(t *testing.T, cap capturedDocument) {
				assert.Equal(t, "report.md", cap.filename)
				assert.Equal(t, []byte("# report"), cap.content)
			},
		},
		{
			name:       "caption over Telegram's 1024-character limit rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "42"},
			file:       gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			caption:    strings.Repeat("x", maxTelegramCaptionChars+1),
			wantErr:    "1024-character limit",
			wantNoHTTP: true,
		},
		{
			name:       "missing chat_id rejected without HTTP",
			dest:       gateway.OutboundDestination{},
			file:       gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			wantErr:    "invalid telegram chat_id",
			wantNoHTTP: true,
		},
		{
			name:       "non-numeric chat_id rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "not-a-number"},
			file:       gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			wantErr:    "invalid telegram chat_id",
			wantNoHTTP: true,
		},
		{
			name:       "chat_id with trailing junk rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "42abc"},
			file:       gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			wantErr:    "invalid telegram chat_id",
			wantNoHTTP: true,
		},
		{
			name:       "empty filename rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "42"},
			file:       gateway.OutboundFile{Name: "", Data: fileBytes},
			wantErr:    "invalid telegram filename",
			wantNoHTTP: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				captures []capturedDocument
			)
			b := newSendFileTestServer(t, &mu, &captures)
			err := b.SendFile(context.Background(), tc.dest, tc.file, tc.caption)
			if tc.wantErr != "" {
				assert.Error(t, err)
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
				}
			} else {
				assert.NoError(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.wantNoHTTP {
				assert.Empty(t, captures, "no HTTP call expected for invalid input")
				return
			}
			assert.Len(t, captures, 1)
			if tc.check != nil {
				tc.check(t, captures[0])
			}
		})
	}
}

// TestSendFileAPIError drives SendFile against a fake Bot API answering with
// a fixed status/body: a gone destination (404, or 400 "chat not found") must
// surface as gateway.InvalidChatError so callers fast-path it, an ok:false
// body must surface its description, and a 500 must stay a plain transient
// error so bounded retries still apply.
func TestSendFileAPIError(t *testing.T) {
	cases := []struct {
		name            string
		status          int
		body            string
		wantErr         string
		wantInvalidChat bool
	}{
		{
			name:    "ok:false response surfaces the description",
			status:  http.StatusOK,
			body:    `{"ok":false,"error_code":400,"description":"Bad Request: file too big"}`,
			wantErr: "file too big",
		},
		{
			name:            "400 chat not found is an invalid chat",
			status:          http.StatusBadRequest,
			body:            `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`,
			wantErr:         "chat not found",
			wantInvalidChat: true,
		},
		{
			name:            "404 is an invalid chat",
			status:          http.StatusNotFound,
			body:            `{"ok":false,"error_code":404,"description":"Not Found"}`,
			wantInvalidChat: true,
		},
		{
			name:    "500 stays a transient error",
			status:  http.StatusInternalServerError,
			body:    `{"ok":false,"error_code":500,"description":"Internal Server Error"}`,
			wantErr: "Internal Server Error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			b := &Bot{token: "test-token", endpoint: server.URL, client: server.Client()}

			err := b.SendFile(context.Background(),
				gateway.OutboundDestination{ExternalID: "42"},
				gateway.OutboundFile{Name: "dino.png", Data: []byte{0x89, 0x50}},
				"")
			if err == nil {
				t.Fatal("expected an error from a failing sendDocument")
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
			if got := errors.Is(err, gateway.ErrInvalidChat); got != tc.wantInvalidChat {
				t.Errorf("errors.Is(ErrInvalidChat) = %v, want %v (err=%v)", got, tc.wantInvalidChat, err)
			}
		})
	}
}

// TestSendFileImplementsFileSender pins the interface contract: *Bot must
// satisfy gateway.FileSender so cmd/famclaw can register it for the
// builtin__send_file tool.
func TestSendFileImplementsFileSender(t *testing.T) {
	var fs gateway.FileSender = &Bot{}
	assert.NotNil(t, fs)
}
