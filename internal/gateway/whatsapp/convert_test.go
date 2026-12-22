package whatsapp

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/famclaw/famclaw/internal/imageutil"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func testJID(user, server string) types.JID {
	return types.JID{User: user, Server: server}
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encoding test PNG: %v", err)
	}
	return buf.Bytes()
}

func TestResolveJID(t *testing.T) {
	cases := []struct {
		name    string
		chatID  string
		wantJID types.JID
		wantErr bool
	}{
		{name: "bare number becomes user JID", chatID: "15551234567", wantJID: testJID("15551234567", "s.whatsapp.net")},
		{name: "surrounding whitespace trimmed", chatID: "  15551234567  ", wantJID: testJID("15551234567", "s.whatsapp.net")},
		{name: "group JID preserved", chatID: "120363312345678901@g.us", wantJID: testJID("120363312345678901", "g.us")},
		{name: "full user JID preserved", chatID: "15551234567@s.whatsapp.net", wantJID: testJID("15551234567", "s.whatsapp.net")},
		{name: "empty chat ID", chatID: "", wantErr: true},
		{name: "whitespace-only chat ID", chatID: "   ", wantErr: true},
		{name: "empty user part", chatID: "@s.whatsapp.net", wantErr: true},
		{name: "malformed JID", chatID: "user@@", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveJID(tc.chatID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveJID(%q) = %v, want error", tc.chatID, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveJID(%q) unexpected error: %v", tc.chatID, err)
			}
			if got != tc.wantJID {
				t.Errorf("resolveJID(%q) = %v, want %v", tc.chatID, got, tc.wantJID)
			}
		})
	}
}

func TestShouldSkip(t *testing.T) {
	normal := types.MessageInfo{}
	normal.Chat = testJID("15551234567", "s.whatsapp.net")
	normal.Sender = normal.Chat
	fromMe := normal
	fromMe.IsFromMe = true
	broadcast := types.MessageInfo{}
	broadcast.Chat = testJID("status", "broadcast")
	broadcast.Sender = broadcast.Chat

	cases := []struct {
		name     string
		info     types.MessageInfo
		text     string
		hasMedia bool
		wantSkip bool
	}{
		{name: "normal text kept", info: normal, text: "hello", wantSkip: false},
		{name: "text-less image kept", info: normal, text: "", hasMedia: true, wantSkip: false},
		{name: "voice note kept", info: normal, text: "", hasMedia: true, wantSkip: false},
		{name: "own echo skipped", info: fromMe, text: "hello", wantSkip: true},
		{name: "status broadcast skipped", info: broadcast, text: "", hasMedia: true, wantSkip: true},
		{name: "content-free message skipped", info: normal, text: "", wantSkip: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSkip(tc.info, tc.text, tc.hasMedia); got != tc.wantSkip {
				t.Errorf("shouldSkip(%q, media=%v) = %v, want %v", tc.text, tc.hasMedia, got, tc.wantSkip)
			}
		})
	}
}

func TestHasMedia(t *testing.T) {
	cases := []struct {
		name string
		msg  *waE2E.Message
		want bool
	}{
		{name: "plain conversation", msg: &waE2E.Message{Conversation: proto.String("hello")}, want: false},
		{name: "extended text only", msg: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("quoted")}}, want: false},
		{name: "empty message", msg: &waE2E.Message{}, want: false},
		{name: "nil message", msg: nil, want: false},
		{name: "image", msg: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}, want: true},
		{name: "audio", msg: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, want: true},
		{name: "image with caption", msg: &waE2E.Message{Conversation: proto.String("look"), ImageMessage: &waE2E.ImageMessage{}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasMedia(tc.msg); got != tc.want {
				t.Errorf("hasMedia() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExtractText(t *testing.T) {
	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{name: "plain conversation", msg: &waE2E.Message{Conversation: proto.String("hello")}, want: "hello"},
		{name: "extended text (reply/quote)", msg: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("quoted body")}}, want: "quoted body"},
		{name: "conversation wins over extended", msg: &waE2E.Message{Conversation: proto.String("a"), ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("b")}}, want: "a"},
		{name: "image caption", msg: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("is this safe for kids?")}}, want: "is this safe for kids?"},
		{name: "audio caption", msg: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Caption: proto.String("voice note question")}}, want: "voice note question"},
		{name: "video caption", msg: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: proto.String("video caption")}}, want: "video caption"},
		{name: "document caption", msg: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("doc caption")}}, want: "doc caption"},
		{name: "conversation wins over caption", msg: &waE2E.Message{Conversation: proto.String("a"), ImageMessage: &waE2E.ImageMessage{Caption: proto.String("b")}}, want: "a"},
		{name: "no text", msg: &waE2E.Message{}, want: ""},
		{name: "nil message", msg: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractText(tc.msg); got != tc.want {
				t.Errorf("extractText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPrepareImage(t *testing.T) {
	smallPNG := testPNG(t, 100, 80)
	oversized := make([]byte, imageutil.MaxImageBytes+1)
	pngMagic := []byte("\x89PNG\r\n\x1a\n")

	cases := []struct {
		name      string
		orig      []byte
		mimetype  string
		wantOK    bool
		wantMime  string
		wantMagic []byte
	}{
		{name: "decodable image preserves format", orig: smallPNG, mimetype: "image/png", wantOK: true, wantMime: "image/png", wantMagic: pngMagic},
		{name: "undecodable but within cap falls back", orig: []byte("not an image"), mimetype: "image/webp", wantOK: true, wantMime: "image/webp"},
		{name: "undecodable with empty mime defaults", orig: []byte("not an image"), mimetype: "", wantOK: true, wantMime: "image/jpeg"},
		{name: "oversized undecodable dropped", orig: oversized, mimetype: "image/png", wantOK: false},
		{name: "over pixel budget dropped", orig: createHeaderOnlyPNG(10000, 10000), mimetype: "image/png", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, mime, ok := prepareImage(tc.orig, tc.mimetype)
			if ok != tc.wantOK {
				t.Fatalf("prepareImage ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				if data != nil || mime != "" {
					t.Errorf("dropped image must return nil data and empty mime, got %d bytes / %q", len(data), mime)
				}
				return
			}
			if mime != tc.wantMime {
				t.Errorf("mime = %q, want %q", mime, tc.wantMime)
			}
			if len(data) == 0 {
				t.Error("kept image has empty data")
			}
			if tc.wantMagic != nil && !bytes.HasPrefix(data, tc.wantMagic) {
				t.Errorf("mime %q but data lacks the expected magic bytes", tc.wantMime)
			}
		})
	}
}

// createHeaderOnlyPNG builds a valid PNG header (IHDR+IEND) declaring the
// given dimensions without any pixel data, so the pixel-budget guard can be
// tested without allocating a huge image.
func createHeaderOnlyPNG(width, height int) []byte {
	chunk := func(typ string, data []byte) []byte {
		out := make([]byte, 12+len(data))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(data)))
		copy(out[4:8], typ)
		copy(out[8:8+len(data)], data)
		binary.BigEndian.PutUint32(out[8+len(data):], crc32.ChecksumIEEE(append([]byte(typ), data...)))
		return out
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // color type: RGB
	out := append([]byte("\x89PNG\r\n\x1a\n"), chunk("IHDR", ihdr)...)
	return append(out, chunk("IEND", nil)...)
}

func TestPrepareAudio(t *testing.T) {
	cases := []struct {
		name     string
		size     int
		mimetype string
		wantOK   bool
		wantMime string
	}{
		{name: "voice note within cap", size: 1024, mimetype: "", wantOK: true, wantMime: "audio/ogg"},
		{name: "explicit mime preserved", size: 1024, mimetype: "audio/mpeg", wantOK: true, wantMime: "audio/mpeg"},
		{name: "oversized dropped", size: maxAudioBytes + 1, mimetype: "audio/ogg", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, mime, ok := prepareAudio(make([]byte, tc.size), tc.mimetype)
			if ok != tc.wantOK {
				t.Fatalf("prepareAudio ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if mime != tc.wantMime {
				t.Errorf("mime = %q, want %q", mime, tc.wantMime)
			}
			if len(data) != tc.size {
				t.Errorf("data length = %d, want %d", len(data), tc.size)
			}
		})
	}
}
