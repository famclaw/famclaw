package whatsapp

import (
	"errors"
	"fmt"
	"strings"

	"github.com/famclaw/famclaw/internal/imageutil"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	// maxAudioBytes caps inbound audio so oversized voice notes never reach
	// the transcriber (matches the transcription max_bytes default).
	maxAudioBytes = 25 * 1024 * 1024
	// imageMaxDim is the longest edge images are downscaled to before the
	// multimodal path (RPi-friendly, mirrors the Telegram gateway).
	imageMaxDim = 1280
	// chunkBudget is the per-message byte budget for outbound text. WhatsApp
	// accepts far longer messages than Telegram, so chunking is a safety net
	// against the platform limit rather than a rendering constraint.
	chunkBudget = 60000
)

// resolveJID maps a gateway chat ID to a WhatsApp JID. Bare numbers become
// @s.whatsapp.net user JIDs (personal DMs); values already containing "@"
// must be full JIDs (groups end in @g.us, broadcasts in @broadcast).
func resolveJID(chatID string) (types.JID, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return types.JID{}, fmt.Errorf("empty WhatsApp chat ID")
	}
	if !strings.Contains(chatID, "@") {
		chatID += "@s.whatsapp.net"
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		return types.JID{}, fmt.Errorf("parsing WhatsApp chat ID %q: %w", chatID, err)
	}
	if jid.User == "" || jid.Server == "" {
		return types.JID{}, fmt.Errorf("WhatsApp chat ID %q has an empty user or server part", chatID)
	}
	return jid, nil
}

// shouldSkip reports whether an inbound message carries nothing the agent can
// act on: echoes of our own sends, WhatsApp status broadcasts, or
// content-free messages (stickers, location pings, reaction-only events).
// Text-less media (image captions omitted, voice notes) is kept so the agent
// can build multimodal parts or transcribe audio.
func shouldSkip(info types.MessageInfo, text string, hasMedia bool) bool {
	if info.IsFromMe {
		return true
	}
	if info.Chat.Server == types.BroadcastServer {
		return true
	}
	return text == "" && !hasMedia
}

// hasMedia reports whether the message carries media this gateway downloads
// (images, audio) — a proto-only check, so callers can decide to skip an
// event without triggering a download.
func hasMedia(m *waE2E.Message) bool {
	return m.GetImageMessage() != nil || m.GetAudioMessage() != nil
}

// extractText pulls the text body from a WhatsApp message. A photo/audio/video/
// document caption lives in the media message's Caption field, not in
// Conversation, so captions are checked as a fallback — otherwise a picture
// sent with "is this safe for kids?" would reach the router with empty text.
func extractText(m *waE2E.Message) string {
	if t := m.GetConversation(); t != "" {
		return t
	}
	if t := m.GetExtendedTextMessage().GetText(); t != "" {
		return t
	}
	for _, caption := range []string{
		m.GetImageMessage().GetCaption(),
		m.GetAudioMessage().GetCaption(),
		m.GetVideoMessage().GetCaption(),
		m.GetDocumentMessage().GetCaption(),
	} {
		if caption != "" {
			return caption
		}
	}
	return ""
}

// prepareImage downscales a downloaded image for the multimodal path and
// enforces the platform byte cap. ResizeImage preserves the source format
// and reports the resulting MIME type; images above the decode pixel budget
// are dropped explicitly instead of falling back to the full-resolution
// original. Undecodable or non-re-encodable images (GIF/WebP) fall back to
// the original bytes with the attachment's own MIME type when they fit the
// cap. ok is false when the image cannot be represented within limits — the
// caller logs and drops it.
func prepareImage(orig []byte, mimetype string) (data []byte, mime string, ok bool) {
	resized, resizedMime, err := imageutil.ResizeImage(orig, imageMaxDim, imageMaxDim)
	if err == nil && resizedMime != "" && len(resized) <= imageutil.MaxImageBytes {
		return resized, resizedMime, true
	}
	if errors.Is(err, imageutil.ErrPixelBudgetExceeded) {
		return nil, "", false
	}
	if len(orig) <= imageutil.MaxImageBytes {
		if mimetype == "" {
			mimetype = "image/jpeg"
		}
		return orig, mimetype, true
	}
	return nil, "", false
}

// prepareAudio validates a downloaded audio attachment against the byte cap
// and supplies a default MIME type. Voice notes are Opus-in-OGG on WhatsApp.
func prepareAudio(orig []byte, mimetype string) (data []byte, mime string, ok bool) {
	if len(orig) > maxAudioBytes {
		return nil, "", false
	}
	if mimetype == "" {
		mimetype = "audio/ogg"
	}
	return orig, mimetype, true
}
