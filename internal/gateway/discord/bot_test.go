package discord

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/imagetest"
)

// testDMCtx is the standard DM identity used by attachment-processing tests.
var testDMCtx = gateway.MsgContext{Gateway: "discord", ExternalID: "123456789012345678"}

func TestDownloadFile(t *testing.T) {
	// Create a test server that serves a test file
	testContent := "This is a test file content"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(testContent))
	}))
	defer server.Close()

	ctx := context.Background()
	data, err := downloadFile(ctx, server.URL, 1024*1024) // 1MB limit
	assert.NoError(t, err)
	assert.Equal(t, testContent, string(data))
}

func TestDownloadFileExceedsLimit(t *testing.T) {
	// Create a test server that serves a file larger than the limit
	testContent := strings.Repeat("a", 1024*1024+1) // 1MB + 1 byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(testContent))
	}))
	defer server.Close()

	ctx := context.Background()
	_, err := downloadFile(ctx, server.URL, 1024*1024) // 1MB limit
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
}

func TestDiscordBotWithFileAttachments(t *testing.T) {
	// This is a basic smoke test to ensure the bot can be created
	// Real integration tests would require mocking the Discord API
	bot := NewWithSandbox("fake-token", "/tmp/test_sandbox", "conversation")
	assert.NotNil(t, bot)
	assert.Equal(t, "discord", bot.Name())
}

func ExampleNewWithSandbox() {
	// Example of creating a Discord bot with sandbox root
	bot := NewWithSandbox("your-discord-token", "/path/to/sandbox", "conversation")
	fmt.Println(bot.Name())
	// Output: discord
}

func TestValidateMIMEExtension(t *testing.T) {
	tests := []struct {
		name     string
		mimeType string
		fileName string
		wantErr  bool
	}{
		// Images: matching extension accepted, mismatch rejected.
		{name: "jpeg as jpg", mimeType: "image/jpeg", fileName: "test.jpg"},
		{name: "jpeg as jpeg", mimeType: "image/jpeg", fileName: "test.jpeg"},
		{name: "png", mimeType: "image/png", fileName: "test.png"},
		{name: "gif", mimeType: "image/gif", fileName: "test.gif"},
		{name: "webp", mimeType: "image/webp", fileName: "test.webp"},
		{name: "jpeg as png mismatch", mimeType: "image/jpeg", fileName: "test.png", wantErr: true},
		{name: "png as jpg mismatch", mimeType: "image/png", fileName: "test.jpg", wantErr: true},
		// Text documents. Regression: text/markdown was once absent from
		// the map, so every .md upload failed closed with
		// "unsupported MIME type". Sibling text types were added with it.
		{name: "plain text", mimeType: "text/plain", fileName: "test.txt"},
		{name: "plain text as pdf mismatch", mimeType: "text/plain", fileName: "test.pdf", wantErr: true},
		{name: "markdown md", mimeType: "text/markdown", fileName: "report.md"},
		{name: "markdown markdown extension", mimeType: "text/markdown", fileName: "notes.markdown"},
		{name: "markdown as txt mismatch", mimeType: "text/markdown", fileName: "report.txt", wantErr: true},
		{name: "x-markdown md", mimeType: "text/x-markdown", fileName: "report.md"},
		{name: "html", mimeType: "text/html", fileName: "page.html"},
		{name: "html htm", mimeType: "text/html", fileName: "page.htm"},
		{name: "html as md mismatch", mimeType: "text/html", fileName: "page.md", wantErr: true},
		{name: "csv", mimeType: "text/csv", fileName: "data.csv"},
		{name: "json", mimeType: "application/json", fileName: "data.json"},
		{name: "json as csv mismatch", mimeType: "application/json", fileName: "data.csv", wantErr: true},
		{name: "pdf", mimeType: "application/pdf", fileName: "test.pdf"},
		{name: "zip", mimeType: "application/zip", fileName: "test.zip"},
		// Audio: voice messages and uploaded audio files.
		{name: "ogg", mimeType: "audio/ogg", fileName: "voice.ogg"},
		{name: "mpeg as mp3", mimeType: "audio/mpeg", fileName: "clip.mp3"},
		{name: "mp3 mime", mimeType: "audio/mp3", fileName: "clip.mp3"},
		{name: "wav", mimeType: "audio/wav", fileName: "sound.wav"},
		{name: "webm", mimeType: "audio/webm", fileName: "voice.webm"},
		{name: "opus", mimeType: "audio/opus", fileName: "voice.opus"},
		{name: "mp4 as m4a", mimeType: "audio/mp4", fileName: "clip.m4a"},
		{name: "ogg as mp3 mismatch", mimeType: "audio/ogg", fileName: "clip.mp3", wantErr: true},
		{name: "mpeg as ogg mismatch", mimeType: "audio/mpeg", fileName: "voice.ogg", wantErr: true},
		// Unsupported types stay rejected (fail closed).
		{name: "octet-stream unsupported", mimeType: "application/octet-stream", fileName: "test.bin", wantErr: true},
		{name: "unknown type", mimeType: "unknown/type", fileName: "test.xyz", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateMIMEExtension(tt.mimeType, tt.fileName)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestProcessFileAttachments pins the inbound file-attachment contract:
// files must (a) be accepted for text/markdown (and the sibling text types)
// and (b) land in the same per-conversation partition the agent's file_*
// tools are confined to, so the "Saved attachment: X" note is resolvable by
// the model instead of pointing at the invisible base root.
func TestProcessFileAttachments(t *testing.T) {
	fileData := []byte("# Report\n\nfamily garden plan")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(fileData)
	}))
	defer ts.Close()

	mdAtt := func(filename string) *discordgo.MessageAttachment {
		return &discordgo.MessageAttachment{
			ContentType: "text/markdown",
			URL:         ts.URL,
			Filename:    filename,
			Size:        len(fileData),
		}
	}

	tests := []struct {
		name        string
		scope       string
		msgCtx      gateway.MsgContext
		att         *discordgo.MessageAttachment
		wantRelPath string // relative to the base sandbox root; "" = expect nothing written
	}{
		{
			name:        "DM markdown lands in conversation partition",
			scope:       "conversation",
			msgCtx:      testDMCtx,
			att:         mdAtt("report.md"),
			wantRelPath: filepath.Join("conversations", "discord", "123456789012345678", "report.md"),
		},
		{
			name:        "empty scope defaults to conversation partition",
			scope:       "",
			msgCtx:      testDMCtx,
			att:         mdAtt("report.md"),
			wantRelPath: filepath.Join("conversations", "discord", "123456789012345678", "report.md"),
		},
		{
			name:        "markdown file with .markdown extension",
			scope:       "conversation",
			msgCtx:      testDMCtx,
			att:         mdAtt("notes.markdown"),
			wantRelPath: filepath.Join("conversations", "discord", "123456789012345678", "notes.markdown"),
		},
		{
			name:        "group message partitions by channel not sender",
			scope:       "conversation",
			msgCtx:      gateway.MsgContext{Gateway: "discord", ExternalID: "123456789012345678", GroupID: "987654321098765432", IsGroup: true},
			att:         mdAtt("report.md"),
			wantRelPath: filepath.Join("conversations", "discord", "987654321098765432", "report.md"),
		},
		{
			name:        "global scope writes to base root",
			scope:       "global",
			msgCtx:      testDMCtx,
			att:         mdAtt("report.md"),
			wantRelPath: "report.md",
		},
		{
			name:        "MIME-extension mismatch rejected",
			scope:       "conversation",
			msgCtx:      testDMCtx,
			att:         &discordgo.MessageAttachment{ContentType: "text/markdown", URL: ts.URL, Filename: "report.txt", Size: len(fileData)},
			wantRelPath: "",
		},
		{
			name:        "unsupported MIME rejected",
			scope:       "conversation",
			msgCtx:      testDMCtx,
			att:         &discordgo.MessageAttachment{ContentType: "application/octet-stream", URL: ts.URL, Filename: "report.bin", Size: len(fileData)},
			wantRelPath: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			bot := NewWithSandbox("fake-token", base, tt.scope)
			ctx := context.Background()

			attachments, notes := bot.processAttachments(ctx, tt.msgCtx, []*discordgo.MessageAttachment{tt.att})

			if tt.wantRelPath == "" {
				assert.Empty(t, attachments)
				assert.Empty(t, notes, "no note should be emitted when the attachment is rejected")
				_, statErr := os.Stat(filepath.Join(base, "conversations"))
				assert.True(t, os.IsNotExist(statErr), "nothing should be written under the base root when rejected")
				return
			}

			assert.Empty(t, attachments, "file attachments produce a note, not a gateway attachment")
			assert.Len(t, notes, 1)
			assert.Equal(t, "Saved attachment: "+filepath.Base(tt.att.Filename), notes[0])

			got, err := os.ReadFile(filepath.Join(base, tt.wantRelPath))
			assert.NoError(t, err, "file must land at %s — the root the agent's file_* tools are confined to", tt.wantRelPath)
			assert.Equal(t, fileData, got)
		})
	}
}

// TestProcessAudioAttachment verifies that a Discord audio attachment
// (e.g. a voice message) is downloaded and delivered as a gateway.Attachment
// with Type "audio" and the correct MIME type.
func TestProcessAudioAttachment(t *testing.T) {
	audioData := []byte("fake-ogg-opus-data")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(audioData)
	}))
	defer ts.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	ctx := context.Background()

	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "audio/ogg",
			URL:         ts.URL,
			Filename:    "voice.ogg",
			Size:        len(audioData),
		},
	}

	attachments, notes := bot.processAttachments(ctx, testDMCtx, atts)

	assert.Len(t, attachments, 1)
	assert.Empty(t, notes)

	att := attachments[0]
	assert.Equal(t, "audio", att.Type)
	assert.Equal(t, "audio/ogg", att.MIMEType)

	decoded, err := base64.StdEncoding.DecodeString(att.Data)
	assert.NoError(t, err)
	assert.Equal(t, audioData, decoded)
}

// TestProcessAudioAttachmentOversized verifies that an audio attachment
// exceeding the size cap is skipped (not silently downloaded).
func TestProcessAudioAttachmentOversized(t *testing.T) {
	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	ctx := context.Background()

	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "audio/ogg",
			URL:         "http://nonexistent.invalid/voice",
			Filename:    "voice.ogg",
			Size:        maxAudioBytes + 1,
		},
	}

	attachments, notes := bot.processAttachments(ctx, testDMCtx, atts)

	assert.Empty(t, attachments)
	assert.Empty(t, notes)
}

// TestProcessImageAndAudioCoexist verifies that a message carrying both
// an image and an audio attachment produces two gateway attachments.
func TestProcessImageAndAudioCoexist(t *testing.T) {
	imgData := []byte("fake-png-data")
	audioData := []byte("fake-mp3-data")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(imgData)
	}))
	defer ts.Close()

	audioTs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(audioData)
	}))
	defer audioTs.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	ctx := context.Background()

	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "image/png",
			URL:         ts.URL,
			Filename:    "photo.png",
			Size:        len(imgData),
		},
		{
			ContentType: "audio/mpeg",
			URL:         audioTs.URL,
			Filename:    "clip.mp3",
			Size:        len(audioData),
		},
	}

	attachments, _ := bot.processAttachments(ctx, testDMCtx, atts)

	assert.Len(t, attachments, 2)
	var hasAudio, hasImage bool
	for _, att := range attachments {
		switch att.Type {
		case "audio":
			hasAudio = true
			assert.Equal(t, "audio/mpeg", att.MIMEType)
		case "image":
			hasImage = true
			assert.Equal(t, "image/png", att.MIMEType)
		}
	}
	assert.True(t, hasAudio, "expected an audio attachment")
	assert.True(t, hasImage, "expected an image attachment")
}

// createNoisyJPEG returns a deterministic random-noise JPEG. Noise is nearly
// incompressible, so the fixture can exceed the 5MB attachment cap while the
// resize path can still downscale it under the cap.
func createNoisyJPEG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	rng := rand.New(rand.NewSource(42))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// TestProcessImageDownscaled verifies that a Discord image is downscaled to
// fit imageutil's constraints before reaching the LLM — the same path the
// Telegram gateway uses.
func TestProcessImageDownscaled(t *testing.T) {
	imgData := imagetest.GradientJPEG(2000, 1000)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(imgData)
	}))
	defer ts.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	atts := []*discordgo.MessageAttachment{
		{ContentType: "image/jpeg", URL: ts.URL, Filename: "photo.jpg", Size: len(imgData)},
	}

	attachments, _ := bot.processAttachments(context.Background(), testDMCtx, atts)
	require.Len(t, attachments, 1)
	assert.Equal(t, "image", attachments[0].Type)
	assert.Equal(t, "image/jpeg", attachments[0].MIMEType)

	decoded, err := base64.StdEncoding.DecodeString(attachments[0].Data)
	require.NoError(t, err)
	img, _, err := image.Decode(bytes.NewReader(decoded))
	require.NoError(t, err)
	bounds := img.Bounds()
	assert.Equal(t, 1280, bounds.Dx())
	assert.Equal(t, 640, bounds.Dy())
}

// TestProcessImageRescuesOversized verifies that an image exceeding the 5MB
// attachment cap is rescued by downscaling instead of being dropped — the
// cap applies to the post-resize payload (Telegram parity).
func TestProcessImageRescuesOversized(t *testing.T) {
	imgData := createNoisyJPEG(2400, 2400)
	require.Greater(t, len(imgData), 5*1024*1024, "test fixture must exceed the 5MB cap")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(imgData)
	}))
	defer ts.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	atts := []*discordgo.MessageAttachment{
		{ContentType: "image/jpeg", URL: ts.URL, Filename: "photo.jpg", Size: len(imgData)},
	}

	attachments, _ := bot.processAttachments(context.Background(), testDMCtx, atts)
	require.Len(t, attachments, 1, "oversized image must be rescued by downscaling")
	assert.Equal(t, "image/jpeg", attachments[0].MIMEType)

	decoded, err := base64.StdEncoding.DecodeString(attachments[0].Data)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(decoded), 5*1024*1024, "rescued payload must fit the cap")
	img, _, err := image.Decode(bytes.NewReader(decoded))
	require.NoError(t, err)
	bounds := img.Bounds()
	assert.Equal(t, 720, bounds.Dx())
	assert.Equal(t, 720, bounds.Dy())
}

// TestProcessImageSkipsOverDownloadCap verifies that an image whose declared
// size exceeds the download ceiling is skipped without being downloaded.
func TestProcessImageSkipsOverDownloadCap(t *testing.T) {
	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "image/jpeg",
			URL:         "http://nonexistent.invalid/photo",
			Filename:    "photo.jpg",
			Size:        maxInboundImageBytes + 1,
		},
	}

	attachments, notes := bot.processAttachments(context.Background(), testDMCtx, atts)
	assert.Empty(t, attachments)
	assert.Empty(t, notes)
}

// TestDownloadImageStreamsOverCap verifies the download ceiling is enforced
// while streaming: a server that pushes more than maxInboundImageBytes must
// be rejected without buffering the whole body.
func TestDownloadImageStreamsOverCap(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		chunk := make([]byte, 64*1024)
		for written := 0; written <= maxInboundImageBytes; written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	data, err := downloadImage(context.Background(), ts.URL)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
	assert.Empty(t, data)
}

// TestProcessImageOverPixelBudgetSkipped verifies that an image whose decoded
// dimensions exceed the pixel budget is skipped explicitly, never forwarded
// at full resolution.
func TestProcessImageOverPixelBudgetSkipped(t *testing.T) {
	bomb := imagetest.HeaderOnlyPNG(10000, 10000) // 100MP > 64MP budget

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(bomb)
	}))
	defer ts.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "image/png",
			URL:         ts.URL,
			Filename:    "bomb.png",
			Size:        len(bomb),
		},
	}

	attachments, notes := bot.processAttachments(context.Background(), testDMCtx, atts)
	assert.Empty(t, attachments)
	assert.Empty(t, notes)
}

// TestProcessImageGIFPassthrough verifies that a GIF attachment (a format
// imageutil cannot re-encode) passes through unchanged with its declared
// MIME type.
func TestProcessImageGIFPassthrough(t *testing.T) {
	gifData := imagetest.GIF(100, 100)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/gif")
		w.Write(gifData)
	}))
	defer ts.Close()

	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	atts := []*discordgo.MessageAttachment{
		{ContentType: "image/gif", URL: ts.URL, Filename: "anim.gif", Size: len(gifData)},
	}

	attachments, _ := bot.processAttachments(context.Background(), testDMCtx, atts)
	require.Len(t, attachments, 1)
	assert.Equal(t, "image/gif", attachments[0].MIMEType)

	decoded, err := base64.StdEncoding.DecodeString(attachments[0].Data)
	require.NoError(t, err)
	assert.Equal(t, gifData, decoded, "GIF must pass through byte-identical")
}

// TestProcessImageAttachmentSandboxSave pins the inbound image persistence
// contract: a validated image must ALSO land in the same per-conversation
// partition the agent's file_* tools are confined to — so image-editing and
// video tools can receive it via the "Saved attachment: X" path — while the
// base64 vision attachment keeps being forwarded unchanged. A sandbox
// failure must never drop the vision attachment.
func TestProcessImageAttachmentSandboxSave(t *testing.T) {
	imgData := imagetest.GradientPNG(640, 480)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(imgData)
	}))
	defer ts.Close()

	pngAtt := func(filename string) *discordgo.MessageAttachment {
		return &discordgo.MessageAttachment{
			ContentType: "image/png",
			URL:         ts.URL,
			Filename:    filename,
			Size:        len(imgData),
		}
	}

	var dmPath = filepath.Join("conversations", "discord", "123456789012345678")
	var groupPath = filepath.Join("conversations", "discord", "987654321098765432")

	tests := []struct {
		name    string
		sandbox string // "conversation" | "global" | "none" | "blocked"
		scope   string
		msgCtx  gateway.MsgContext
		atts    []*discordgo.MessageAttachment
		// wantSaved lists paths relative to the bot's sandbox base root;
		// nil means nothing may be saved.
		wantSaved []string
		wantNotes []string
	}{
		{
			name:      "DM image is saved to the conversation partition and noted",
			sandbox:   "conversation",
			scope:     "conversation",
			msgCtx:    testDMCtx,
			atts:      []*discordgo.MessageAttachment{pngAtt("photo.png")},
			wantSaved: []string{filepath.Join(dmPath, "photo.png")},
			wantNotes: []string{"Saved attachment: photo.png"},
		},
		{
			name:      "empty scope defaults to the conversation partition",
			sandbox:   "conversation",
			scope:     "",
			msgCtx:    testDMCtx,
			atts:      []*discordgo.MessageAttachment{pngAtt("photo.png")},
			wantSaved: []string{filepath.Join(dmPath, "photo.png")},
			wantNotes: []string{"Saved attachment: photo.png"},
		},
		{
			name:      "global scope saves at the sandbox base root",
			sandbox:   "conversation",
			scope:     "global",
			msgCtx:    testDMCtx,
			atts:      []*discordgo.MessageAttachment{pngAtt("photo.png")},
			wantSaved: []string{"photo.png"},
			wantNotes: []string{"Saved attachment: photo.png"},
		},
		{
			name:      "group message partitions by channel not sender",
			sandbox:   "conversation",
			scope:     "conversation",
			msgCtx:    gateway.MsgContext{Gateway: "discord", ExternalID: "123456789012345678", GroupID: "987654321098765432", IsGroup: true},
			atts:      []*discordgo.MessageAttachment{pngAtt("photo.png")},
			wantSaved: []string{filepath.Join(groupPath, "photo.png")},
			wantNotes: []string{"Saved attachment: photo.png"},
		},
		{
			name:      "duplicate filenames are collision-safe",
			sandbox:   "conversation",
			scope:     "conversation",
			msgCtx:    testDMCtx,
			atts:      []*discordgo.MessageAttachment{pngAtt("photo.png"), pngAtt("photo.png")},
			wantSaved: []string{filepath.Join(dmPath, "photo.png"), filepath.Join(dmPath, "photo-1.png")},
			wantNotes: []string{"Saved attachment: photo.png", "Saved attachment: photo-1.png"},
		},
		{
			name:      "empty filename derives the extension from the final MIME type",
			sandbox:   "conversation",
			scope:     "conversation",
			msgCtx:    testDMCtx,
			atts:      []*discordgo.MessageAttachment{pngAtt("")},
			wantSaved: []string{filepath.Join(dmPath, "image.png")},
			wantNotes: []string{"Saved attachment: image.png"},
		},
		{
			name:    "no sandbox configured: vision attachment still forwarded, nothing saved",
			sandbox: "none",
			scope:   "conversation",
			msgCtx:  testDMCtx,
			atts:    []*discordgo.MessageAttachment{pngAtt("photo.png")},
		},
		{
			name:    "sandbox write failure still forwards the vision attachment",
			sandbox: "blocked",
			scope:   "conversation",
			msgCtx:  testDMCtx,
			atts:    []*discordgo.MessageAttachment{pngAtt("photo.png")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			var bot *Bot
			switch tt.sandbox {
			case "none":
				bot = NewWithSandbox("fake-token", "", tt.scope)
			case "blocked":
				// A regular file where the sandbox tree would be created
				// makes every directory creation inside WriteAttachment
				// fail, simulating an unwritable sandbox. It lives outside
				// the walked base so the "nothing saved" check stays clean.
				other := t.TempDir()
				blocker := filepath.Join(other, "blocked")
				require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
				bot = NewWithSandbox("fake-token", blocker, tt.scope)
			default:
				bot = NewWithSandbox("fake-token", base, tt.scope)
			}

			attachments, notes := bot.processAttachments(context.Background(), tt.msgCtx, tt.atts)

			// Vision forwarding must not depend on the sandbox write: every
			// validated image still produces an image attachment.
			require.Len(t, attachments, len(tt.atts))
			for _, att := range attachments {
				assert.Equal(t, "image", att.Type)
				assert.Equal(t, "image/png", att.MIMEType)
			}

			assert.Equal(t, tt.wantNotes, notes)

			if tt.wantSaved == nil {
				var saved []string
				err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						saved = append(saved, path)
					}
					return err
				})
				require.NoError(t, err)
				assert.Empty(t, saved, "no file should be written when the sandbox save is skipped")
				return
			}

			for i, rel := range tt.wantSaved {
				got, err := os.ReadFile(filepath.Join(base, rel))
				require.NoError(t, err, "saved image must land at %s — the root the agent's file_* tools are confined to", rel)
				decoded, err := base64.StdEncoding.DecodeString(attachments[i].Data)
				require.NoError(t, err)
				assert.Equal(t, decoded, got, "the saved file must be exactly the forwarded vision bytes")
			}
		})
	}
}

// TestProcessImageMismatchedExtensionNeverWritten is a regression test for the
// review finding that a renamed upload (payload.html, payload.sh, payload.exe)
// could be persisted into the sandbox with an extension that lies about its
// image content — which the agent's file_* tools and downstream consumers trust
// by extension. The saved name must derive from the validated MIME type, so the
// dangerous extension is never written even though the vision attachment is
// still forwarded unchanged.
func TestProcessImageMismatchedExtensionNeverWritten(t *testing.T) {
	imgData := imagetest.GradientPNG(640, 480)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(imgData)
	}))
	defer ts.Close()

	dmPath := filepath.Join("conversations", "discord", "123456789012345678")

	for _, ext := range []string{".html", ".htm", ".sh", ".exe", ".bat", ".js"} {
		t.Run(ext, func(t *testing.T) {
			base := t.TempDir()
			bot := NewWithSandbox("fake-token", base, "conversation")
			att := &discordgo.MessageAttachment{
				ContentType: "image/png",
				URL:         ts.URL,
				Filename:    "payload" + ext,
				Size:        len(imgData),
			}

			attachments, notes := bot.processAttachments(context.Background(), testDMCtx, []*discordgo.MessageAttachment{att})

			// Vision forwarding is unaffected by the naming guard.
			require.Len(t, attachments, 1)
			assert.Equal(t, "image", attachments[0].Type)

			// The safe, MIME-derived name is written with the vision bytes ...
			assert.Equal(t, []string{"Saved attachment: image.png"}, notes)
			saved, err := os.ReadFile(filepath.Join(base, dmPath, "image.png"))
			require.NoError(t, err, "safe derived name must be written")
			decoded, err := base64.StdEncoding.DecodeString(attachments[0].Data)
			require.NoError(t, err)
			assert.Equal(t, decoded, saved)

			// ... and the dangerous extension never appears in the sandbox.
			var written []string
			require.NoError(t, filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					written = append(written, d.Name())
				}
				return err
			}))
			for _, name := range written {
				assert.NotEqual(t, ext, filepath.Ext(name), "dangerous extension %q must never be written", ext)
			}
		})
	}
}

// TestProcessAudioAttachmentDownloadFailure verifies that when the audio
// file cannot be downloaded, the error is surfaced via log (not silently
// dropped) and no audio attachment is produced.
func TestProcessAudioAttachmentDownloadFailure(t *testing.T) {
	bot := NewWithSandbox("fake-token", t.TempDir(), "conversation")
	ctx := context.Background()

	atts := []*discordgo.MessageAttachment{
		{
			ContentType: "audio/ogg",
			URL:         "http://127.0.0.1:0/voice", // port 0 — nothing listening
			Filename:    "voice.ogg",
			Size:        100,
		},
	}

	attachments, _ := bot.processAttachments(ctx, testDMCtx, atts)
	assert.Empty(t, attachments)
}

// TestSendOpensDMChannel verifies that proactive delivery to a Discord user
// opens a DM channel (UserChannelCreate) and sends the message to the DM
// channel ID — never to the bare user ID, which would 404 as "Unknown
// Channel". It also confirms the resolved DM channel is cached so a second
// send reuses it instead of re-opening.
func TestSendOpensDMChannel(t *testing.T) {
	var (
		mu             sync.Mutex
		dmOpenCount    int
		sentChannelIDs []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain the request body before responding so the httptest connection is not
		// left in a half-read state.
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		switch {
		case strings.HasSuffix(r.URL.Path, "/dm"):
			mu.Lock()
			dmOpenCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"dm-channel-456","type":1}`))
		case strings.Contains(r.URL.Path, "/channels/") && strings.HasSuffix(r.URL.Path, "/messages"):
			seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			// path: /channels/{channelID}/messages
			mu.Lock()
			sentChannelIDs = append(sentChannelIDs, seg[len(seg)-2])
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	origUserChannels := discordgo.EndpointUserChannels
	origChannelMessages := discordgo.EndpointChannelMessages
	discordgo.EndpointUserChannels = func(string) string { return server.URL + "/dm" }
	discordgo.EndpointChannelMessages = func(cID string) string {
		return server.URL + "/channels/" + cID + "/messages"
	}
	defer func() {
		discordgo.EndpointUserChannels = origUserChannels
		discordgo.EndpointChannelMessages = origChannelMessages
	}()

	session, err := discordgo.New("Bot test-token")
	assert.NoError(t, err)
	// Use a short-timeout, no-keep-alive client so each request is independent
	// and does not depend on connection reuse into the httptest server.
	session.Client = &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	b := &Bot{session: session}

	// The recipient is a USER id (as stored in gateway_accounts.external_id).
	userID := "user-123"
	assert.NoError(t, b.Send(context.Background(), userID, "hello julia"))

	mu.Lock()
	defer mu.Unlock()
	if dmOpenCount != 1 {
		t.Errorf("expected UserChannelCreate called once, got %d", dmOpenCount)
	}
	if len(sentChannelIDs) != 1 {
		t.Fatalf("expected 1 message send, got %d", len(sentChannelIDs))
	}
	if sentChannelIDs[0] == userID {
		t.Error("message sent to the user ID directly; must use the DM channel ID")
	}
	if sentChannelIDs[0] != "dm-channel-456" {
		t.Errorf("sent to channel %q, want DM channel %q", sentChannelIDs[0], "dm-channel-456")
	}

	// Second delivery must reuse the cached DM channel (no new UserChannelCreate).
	// We verify this with a direct dmChannelID lookup — a cache hit makes no HTTP
	// request, so UserChannelCreate is not invoked again. (A second full Send via
	// the discordgo REST client against the httptest server is unreliable, so we
	// exercise the cache directly.)
	cachedID, err := b.dmChannelID(context.Background(), userID)
	assert.NoError(t, err)
	if cachedID != "dm-channel-456" {
		t.Errorf("cached dm channel = %q, want %q", cachedID, "dm-channel-456")
	}
	if dmOpenCount != 1 {
		t.Errorf("expected DM channel cached (still 1 open), got %d", dmOpenCount)
	}
	if len(sentChannelIDs) != 1 {
		t.Errorf("expected 1 total send, got %d", len(sentChannelIDs))
	}
}

// capturedFile holds one multipart file upload as observed by the test
// server: filename, raw content, and the payload JSON (caption).
type capturedFile struct {
	channelID string
	filename  string
	content   []byte
	payload   string
}

// newSendFileTestServer stands up an httptest server capturing file uploads
// and returns a Bot whose discordgo session points at it, plus the capture.
func newSendFileTestServer(t *testing.T, captures *[]capturedFile, mu *sync.Mutex) (*Bot, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/dm") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"dm-channel-456","type":1}`))
			return
		}
		if !strings.Contains(r.URL.Path, "/channels/") || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// Parse the multipart upload: discordgo sends payload_json plus
		// files[0] (filename in the part header).
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, "multipart parse: "+err.Error(), http.StatusBadRequest)
			return
		}
		seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		// path: /channels/{channelID}/messages
		cap := capturedFile{channelID: seg[1]}
		if val := r.MultipartForm.Value["payload_json"]; len(val) > 0 {
			var payload struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal([]byte(val[0]), &payload)
			cap.payload = payload.Content
		}
		if fh := r.MultipartForm.File["files[0]"]; len(fh) == 1 {
			cap.filename = fh[0].Filename
			f, perr := fh[0].Open()
			if perr == nil {
				cap.content, _ = io.ReadAll(f)
				_ = f.Close()
			}
		}
		*captures = append(*captures, cap)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg-1"}`))
	}))

	origUserChannels := discordgo.EndpointUserChannels
	origChannelMessages := discordgo.EndpointChannelMessages
	discordgo.EndpointUserChannels = func(string) string { return server.URL + "/dm" }
	discordgo.EndpointChannelMessages = func(cID string) string {
		return server.URL + "/channels/" + cID + "/messages"
	}
	t.Cleanup(func() {
		discordgo.EndpointUserChannels = origUserChannels
		discordgo.EndpointChannelMessages = origChannelMessages
		server.Close()
	})

	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	session.Client = &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	return &Bot{session: session}, server
}

// TestSendFile is the regression test for the "butler cannot send files"
// defect: the outbound path must deliver the attachment to the requester's
// current conversation — the group channel when GroupID is set, the DM
// channel otherwise — with the file bytes and caption intact.
func TestSendFile(t *testing.T) {
	fileBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}

	tests := []struct {
		name          string
		dest          gateway.OutboundDestination
		file          gateway.OutboundFile
		caption       string
		wantErr       string
		wantChannelID string
		wantNoHTTP    bool
	}{
		{
			name:          "group chat posts to the conversation channel",
			dest:          gateway.OutboundDestination{ExternalID: "user-9", GroupID: "channel-77"},
			file:          gateway.OutboundFile{Name: "dino.png", Data: fileBytes},
			caption:       "here is your dinosaur",
			wantChannelID: "channel-77",
		},
		{
			name:          "dm opens a DM channel then posts there",
			dest:          gateway.OutboundDestination{ExternalID: "user-9"},
			file:          gateway.OutboundFile{Name: "report.md", Data: []byte("# report")},
			caption:       "the report you asked for",
			wantChannelID: "dm-channel-456",
		},
		{
			name:       "empty filename rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "user-9"},
			file:       gateway.OutboundFile{Name: "", Data: fileBytes},
			wantErr:    "invalid discord filename",
			wantNoHTTP: true,
		},
		{
			name:       "filename with path separator rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "user-9"},
			file:       gateway.OutboundFile{Name: "a/b.png", Data: fileBytes},
			wantErr:    "invalid discord filename",
			wantNoHTTP: true,
		},
		{
			name:       "filename over 100 bytes rejected without HTTP",
			dest:       gateway.OutboundDestination{ExternalID: "user-9"},
			file:       gateway.OutboundFile{Name: strings.Repeat("x", 101) + ".png", Data: fileBytes},
			wantErr:    "invalid discord filename",
			wantNoHTTP: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var captures []capturedFile
			b, _ := newSendFileTestServer(t, &captures, &mu)
			err := b.SendFile(context.Background(), tc.dest, tc.file, tc.caption)
			if tc.wantErr != "" {
				assert.Error(t, err)
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want containing %q", err, tc.wantErr)
				}
			} else {
				assert.NoError(t, err)
			}
			if tc.wantNoHTTP {
				mu.Lock()
				defer mu.Unlock()
				assert.Empty(t, captures, "no HTTP call expected for invalid filenames")
				return
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Len(t, captures, 1)
			cap := captures[0]
			assert.Equal(t, tc.wantChannelID, cap.channelID)
			assert.Equal(t, tc.file.Name, cap.filename)
			assert.Equal(t, tc.file.Data, cap.content)
			assert.Equal(t, tc.caption, cap.payload)
		})
	}
}

// TestSendFileStaleDMChannelRecovery is the regression test for the
// stale-DM-cache asymmetry the first review flagged: Send used
// to invalidate a cached DM channel only on text-send failure, so a file
// delivery to a user who had removed-and-re-added the bot would keep hitting
// the dead cached channel forever. SendFile now shares Send's recovery:
// prime the cache with a stale channel, deliver, and assert one
// invalidation + re-open + successful post to the fresh channel.
func TestSendFileStaleDMChannelRecovery(t *testing.T) {
	var (
		mu                        sync.Mutex
		dmOpenCount               int
		failedChannels, sentFiles []capturedFile
	)
	// The cache is primed, so the ONLY UserChannelCreate is the re-open on
	// recovery — it must return the fresh channel.
	dmIDs := []string{"fresh-2"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/dm") {
			dmOpenCount++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"id":%q,"type":1}`, dmIDs[dmOpenCount-1])))
			return
		}
		if !strings.Contains(r.URL.Path, "/channels/") || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		channelID := seg[1]
		if channelID == "stale-1" {
			// The classic failure: bot removed from the user's DMs.
			http.Error(w, `{"message":"Unknown Channel","code":10015}`, http.StatusNotFound)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, "multipart parse: "+err.Error(), http.StatusBadRequest)
			return
		}
		cap := capturedFile{channelID: channelID}
		if fh := r.MultipartForm.File["files[0]"]; len(fh) == 1 {
			cap.filename = fh[0].Filename
			f, perr := fh[0].Open()
			if perr == nil {
				cap.content, _ = io.ReadAll(f)
				_ = f.Close()
			}
		}
		sentFiles = append(sentFiles, cap)
		_ = failedChannels
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg-1"}`))
	}))
	t.Cleanup(server.Close)

	origUserChannels := discordgo.EndpointUserChannels
	origChannelMessages := discordgo.EndpointChannelMessages
	discordgo.EndpointUserChannels = func(string) string { return server.URL + "/dm" }
	discordgo.EndpointChannelMessages = func(cID string) string {
		return server.URL + "/channels/" + cID + "/messages"
	}
	t.Cleanup(func() {
		discordgo.EndpointUserChannels = origUserChannels
		discordgo.EndpointChannelMessages = origChannelMessages
	})

	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	session.Client = &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	b := &Bot{session: session}

	// Prime the cache with a stale channel, as a previous send would have.
	b.dmCache.Store("user-123", "stale-1")

	dest := gateway.OutboundDestination{ExternalID: "user-123"}
	file := gateway.OutboundFile{Name: "dino.png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}
	if err := b.SendFile(context.Background(), dest, file, "your dinosaur"); err != nil {
		t.Fatalf("SendFile with stale DM cache: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if dmOpenCount != 1 {
		t.Errorf("UserChannelCreate calls = %d, want exactly 1 (one invalidation + re-open)", dmOpenCount)
	}
	if len(sentFiles) != 1 {
		t.Fatalf("successful posts = %d, want 1", len(sentFiles))
	}
	if sentFiles[0].channelID != "fresh-2" {
		t.Errorf("file posted to channel %q, want fresh DM %q", sentFiles[0].channelID, "fresh-2")
	}
	if string(sentFiles[0].content) != string(file.Data) {
		t.Errorf("file content = %q, want fixture bytes", sentFiles[0].content)
	}
	if cached, _ := b.dmCache.Load("user-123"); cached != "fresh-2" {
		t.Errorf("cache after recovery = %v, want fresh channel %q", cached, "fresh-2")
	}
}

// TestWrapInvalidChat verifies that a discordgo REST 404 (dead channel or
// user) is upgraded to gateway.InvalidChatError — the fast-path signal that
// the destination is gone — while transient failures (5xx, transport
// errors) pass through unchanged.
func TestWrapInvalidChat(t *testing.T) {
	rest404 := &discordgo.RESTError{
		Response:     &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found"},
		ResponseBody: []byte(`{"message":"Unknown Channel","code":0}`),
	}
	rest500 := &discordgo.RESTError{
		Response: &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error"},
	}
	cases := []struct {
		name        string
		err         error
		wantInvalid bool
	}{
		{"404 rest error", rest404, true},
		// Wrap via the error interface like the production retry path does:
		// Go 1.27 vet rejects %w on a concrete pointer whose value type
		// implements error ("defeats errors.Is").
		{"404 wrapped by the retry path", fmt.Errorf("reopening discord DM for 42: %w", error(rest404)), true},
		{"500 rest error", rest500, false},
		{"plain transport error", fmt.Errorf("sending discord message: connection reset by peer"), false},
		{"rest error without response", &discordgo.RESTError{}, false},
		{"nil error", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapInvalidChat("12345", tc.err)
			if invalid := errors.Is(got, gateway.ErrInvalidChat); invalid != tc.wantInvalid {
				t.Errorf("errors.Is(ErrInvalidChat) = %v, want %v (err=%v)", invalid, tc.wantInvalid, got)
			}
		})
	}
}

// TestSendDeadChannelInvalidChat drives Send end to end against a fake API
// that answers with a fixed status: a 404 (destination gone, surviving the
// stale-cache recovery) must surface as gateway.InvalidChatError, a 500 as a
// plain transient error so bounded retries still apply.
func TestSendDeadChannelInvalidChat(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		wantInvalid bool
	}{
		{"404 unknown channel", http.StatusNotFound, true},
		{"500 transient", http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"Unknown Channel","code":0}`))
			}))
			defer server.Close()

			origUserChannels := discordgo.EndpointUserChannels
			discordgo.EndpointUserChannels = func(string) string { return server.URL + "/dm" }
			t.Cleanup(func() { discordgo.EndpointUserChannels = origUserChannels })

			session, err := discordgo.New("Bot test-token")
			if err != nil {
				t.Fatalf("discordgo.New: %v", err)
			}
			session.Client = &http.Client{Timeout: 5 * time.Second}
			b := &Bot{session: session}

			err = b.Send(context.Background(), "user-123", "hi")
			if err == nil {
				t.Fatal("expected an error from a failing send")
			}
			if invalid := errors.Is(err, gateway.ErrInvalidChat); invalid != tc.wantInvalid {
				t.Errorf("errors.Is(ErrInvalidChat) = %v, want %v (err=%v)", invalid, tc.wantInvalid, err)
			}
		})
	}
}
