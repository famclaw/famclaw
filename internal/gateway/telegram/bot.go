// Package telegram provides a Telegram Bot API gateway for FamClaw.
// Uses long-polling — no webhook required, works behind NAT/RPi.
package telegram

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/imageutil"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/sandboxpath"
)

const maxAudioBytes = 25 * 1024 * 1024 // 25MB cap (matches transcription max_bytes default)

// maxDocumentBytes is the maximum size in bytes for an inbound document
// attachment (25MB — same cap Discord applies to file attachments).
const maxDocumentBytes = 25 * 1024 * 1024

// documentTooLargeNote is the honest user-facing note appended when an
// inbound document exceeds maxDocumentBytes.
const documentTooLargeNote = "Received a document, but it could not be saved: it exceeds the 25 MB limit."

// maxTelegramCaptionChars is Telegram's caption limit for sendDocument and
// friends (1024 characters). An over-long caption is rejected locally with an
// actionable error instead of failing at the Telegram API.
const maxTelegramCaptionChars = 1024

// Bot is a Telegram gateway using the Bot API with long-polling.
type Bot struct {
	token    string
	endpoint string // Bot API base URL (defaults to https://api.telegram.org)
	client   *http.Client
	// sandboxRoot is the configured base sandbox root. When non-empty,
	// inbound document and photo attachments are written into the
	// per-conversation (or global, per sandboxScope) partition so the
	// agent's file_* tools can resolve them (see internal/sandboxpath).
	sandboxRoot string
	// sandboxScope selects the partitioning for inbound file attachments:
	// "global" writes into sandboxRoot directly, "" and "conversation"
	// write into the per-conversation partition (see internal/sandboxpath).
	sandboxScope string
	// botID/botUsername identify the bot itself (from getMe at startup) so
	// group messages can be checked for @mentions / replies to the bot
	// (issue #560). Empty username means mention detection is unavailable
	// and group messages stay passive. lastGetMeRetry throttles the lazy
	// re-resolution retry so a transient startup failure does not silence
	// groups for the whole process lifetime.
	botID          int64
	botUsername    string
	lastGetMeRetry time.Time
}

// defaultEndpoint is the public Telegram Bot API host.
const defaultEndpoint = "https://api.telegram.org"

// New creates a Telegram bot with the given token. Inbound document
// attachments are not persisted (no sandbox root configured); use
// NewWithSandbox to enable that.
func New(token string) *Bot {
	return NewWithSandbox(token, "", "")
}

// NewWithSandbox creates a Telegram bot with the given token, sandbox base
// root, and sandbox scope ("global" or "conversation"; "" defaults to
// "conversation"). Inbound document and photo attachments are written into
// the partition resolved by internal/sandboxpath so the agent's file_*
// tools can resolve them.
func NewWithSandbox(token string, sandboxRoot string, sandboxScope string) *Bot {
	return &Bot{
		token:        token,
		endpoint:     defaultEndpoint,
		sandboxRoot:  sandboxRoot,
		sandboxScope: sandboxScope,
		client: &http.Client{
			Timeout: 60 * time.Second, // long-poll timeout
		},
	}
}

func (b *Bot) Name() string { return "telegram" }

// resolveIdentity fetches the bot's own user info (id + username) once at
// startup so group messages can be checked for @mentions / replies to the
// bot (issue #560). Best-effort: on failure the username stays empty,
// mention detection is off, and group messages are captured passively
// instead of triggering turns.
func (b *Bot) resolveIdentity(ctx context.Context) {
	u := fmt.Sprintf("%s/bot%s/getMe", b.endpoint, b.token)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		// A malformed endpoint makes NewRequestWithContext return a
		// *url.Error whose message embeds the full URL — including the bot
		// token — so redact it exactly like the Do branch below.
		log.Printf("[telegram] getMe request: %v — group mention detection disabled", notify.RedactWebhookURLInError(err))
		return
	}
	resp, err := b.client.Do(req)
	if err != nil {
		log.Printf("[telegram] getMe: %v — group mention detection disabled", notify.RedactWebhookURLInError(err))
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var result struct {
		OK     bool   `json:"ok"`
		Result tgUser `json:"result"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		log.Printf("[telegram] getMe: malformed response: %v — group mention detection disabled", err)
		return
	}
	if !result.OK {
		// HTTP 200 with ok=false (e.g. revoked or malformed token): err is
		// nil on this path, so log the API's own description instead of a
		// nil placeholder — this is the branch that silently disables group
		// mention gating, and the reason must be visible.
		reason := strings.TrimSpace(string(body))
		if len(reason) > 200 {
			reason = reason[:200] + "…"
		}
		log.Printf("[telegram] getMe: API rejected request (ok=false): %s — group mention detection disabled", reason)
		return
	}
	b.botID = result.Result.ID
	b.botUsername = result.Result.Username
	log.Printf("[telegram] connected as @%s", b.botUsername)
}

// identityRetryInterval throttles lazy getMe retries: a startup failure
// must not silence group mention detection for the whole process
// lifetime, but a persistently failing endpoint must not be hit on
// every inbound message either.
const identityRetryInterval = 5 * time.Minute

// ensureIdentity retries a failed startup getMe (throttled) so a transient
// error — DNS blip, rate limit, momentary rejection — does not leave the
// bot unable to detect mentions in group chats until restart.
func (b *Bot) ensureIdentity(ctx context.Context) {
	if b.botUsername != "" || b.botID != 0 {
		return
	}
	if time.Since(b.lastGetMeRetry) < identityRetryInterval {
		return
	}
	b.lastGetMeRetry = time.Now()
	b.resolveIdentity(ctx)
}

// mentionsBot reports whether a Telegram message addresses the bot: a
// "mention" entity matching @botUsername (case-insensitive), a
// "text_mention" entity for the bot's user, or a plain-text @botUsername
// token (covers clients that deliver no entities). text is the message's
// resolved content (Text or Caption for media) — entity offsets and the
// plain-text fallback are evaluated against the same string that gets
// stripped and sent, so a mention in a photo caption counts too.
func mentionsBot(m *tgMessage, text, username string, botID int64) bool {
	for _, e := range m.Entities {
		switch e.Type {
		case "mention":
			if username == "" {
				continue
			}
			// Telegram entity offsets are UTF-16 code units; convert to
			// byte offsets so a multi-byte or non-BMP character before
			// the mention does not shift the slice.
			start := utf16ToByteOffset(text, e.Offset)
			end := utf16ToByteOffset(text, e.Offset+e.Length)
			if start < 0 || end < 0 || end <= start || end > len(text) {
				continue
			}
			if strings.EqualFold(text[start:end], "@"+username) {
				return true
			}
		case "text_mention":
			if botID != 0 && e.User != nil && e.User.ID == botID {
				return true
			}
		}
	}
	return plainTextMentionsBot(text, username)
}

// utf16ToByteOffset converts a UTF-16 code-unit index (Telegram's entity
// offset unit) to a byte index in the UTF-8 string s. Returns -1 when the
// index is negative or past the end of s.
func utf16ToByteOffset(s string, utf16Index int) int {
	if utf16Index < 0 {
		return -1
	}
	byteIndex, units := 0, 0
	for _, r := range s {
		if units >= utf16Index {
			break
		}
		runeLen := utf8.RuneLen(r)
		unitLen := 1
		if r > 0xFFFF {
			unitLen = 2 // surrogate pair
		}
		if units+unitLen > utf16Index {
			return -1 // index lands inside a surrogate pair
		}
		units += unitLen
		byteIndex += runeLen
	}
	if units < utf16Index {
		return -1
	}
	return byteIndex
}

// plainTextMentionsBot reports whether text contains an @username token
// (case-insensitive, with a username-character boundary on both sides so
// neither "@botnameX" nor "anna@botname.example" counts as a mention of
// "@botname"). Boundary and fold semantics live in the shared
// gateway.MentionsToken so they cannot drift from the WhatsApp trigger
// matching.
func plainTextMentionsBot(text, username string) bool {
	if username == "" {
		return false
	}
	return gateway.MentionsToken(text, "@"+username)
}

// stripBotMentions removes every standalone @botUsername token from text
// and tidies the whitespace left behind, so the prompt carries the
// question text only (issue #560). Tokens embedded in longer usernames or
// emails ("anna@botname.example") are kept. Semantics live in the shared
// gateway.StripToken.
func stripBotMentions(text, username string) string {
	if username == "" {
		return text
	}
	return gateway.StripToken(text, "@"+username)
}

// Start begins long-polling for updates. Blocks until ctx is cancelled.
func (b *Bot) Start(ctx context.Context, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) error {
	b.resolveIdentity(ctx)
	offset := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		updates, err := b.getUpdates(ctx, offset)
		if err != nil {
			log.Printf("[telegram] poll error: %v", notify.RedactWebhookURLInError(err))
			time.Sleep(2 * time.Second)
			continue
		}

		for _, u := range updates {
			offset = u.UpdateID + 1
			if shouldSkipUpdate(u.Message) {
				continue
			}

			displayName := strings.TrimSpace(u.Message.From.FirstName + " " + u.Message.From.LastName)
			if displayName == "" {
				displayName = u.Message.From.Username
			}
			// Check if this is a photo message
			var photoData []byte
			var mimeType string
			var photoName string
			if u.Message.Photo != nil && len(u.Message.Photo) > 0 {
				// Get the largest photo (last one in the array)
				photoSize := u.Message.Photo[len(u.Message.Photo)-1]

				// Download the photo file
				fileInfo, err := b.getFile(ctx, photoSize.FileID)
				if err != nil {
					log.Printf("[telegram] failed to get file info: %v", notify.RedactWebhookURLInError(err))
				} else if fileInfo != nil {
					// Suggested sandbox filename: Telegram photo file paths
					// carry the stored name and extension (e.g.
					// "photos/file_123.jpg"); WriteAttachment reduces it to
					// its base component anyway.
					if fileInfo.FilePath != "" {
						photoName = filepath.Base(fileInfo.FilePath)
					}
					// Download the actual file data
					origData, err := b.downloadFile(ctx, fileInfo.FilePath, 0)
					if err != nil {
						log.Printf("[telegram] failed to download file: %v", notify.RedactWebhookURLInError(err))
					} else {
						// Downscale before sending so large photos fit the
						// LLM's vision limits and the byte cap (same flow as
						// the Discord gateway).
						resizedData, mime, err := imageutil.ResizeImage(origData, imageutil.MaxImageWidth, imageutil.MaxImageHeight)
						skipPhoto := false
						if errors.Is(err, imageutil.ErrPixelBudgetExceeded) {
							// Skip explicitly rather than forwarding the
							// full-resolution original: decoding would risk
							// the memory budget, and forwarding would exceed
							// the byte cap and the LLM's vision limits.
							log.Printf("[telegram] image exceeds pixel budget, skipping: %v", err)
							skipPhoto = true
						} else if err != nil {
							log.Printf("[telegram] failed to resize image: %v", err)
							resizedData = origData
						}
						if !skipPhoto {
							if mime == "" {
								// Passed through unchanged (e.g. GIF/WebP):
								// determine MIME type from the file extension.
								if strings.HasSuffix(strings.ToLower(fileInfo.FilePath), ".png") {
									mime = "image/png"
								} else {
									mime = "image/jpeg"
								}
							}
							mimeType = mime
							photoData = resizedData
						}
					}
					// Check the size after potential resize
					if len(photoData) > imageutil.MaxImageBytes {
						log.Printf("[telegram] image %d bytes exceeds %d cap, falling back to original", len(photoData), imageutil.MaxImageBytes)
						photoData = origData
					}
				}
			}
			// Check for voice notes / audio files
			var audioData []byte
			var audioMimeType string
			if u.Message.Voice != nil {
				fileInfo, err := b.getFile(ctx, u.Message.Voice.FileID)
				if err != nil {
					log.Printf("[telegram] failed to get voice file info: %v", notify.RedactWebhookURLInError(err))
				} else if fileInfo != nil {
					voiceData, err := b.downloadFile(ctx, fileInfo.FilePath, 0)
					if err != nil {
						log.Printf("[telegram] failed to download voice: %v", notify.RedactWebhookURLInError(err))
					} else {
						audioData = voiceData
						audioMimeType = "audio/ogg"
						if u.Message.Voice.MimeType != "" {
							audioMimeType = u.Message.Voice.MimeType
						}
					}
				}
			}
			if audioData == nil && u.Message.Audio != nil {
				fileInfo, err := b.getFile(ctx, u.Message.Audio.FileID)
				if err != nil {
					log.Printf("[telegram] failed to get audio file info: %v", notify.RedactWebhookURLInError(err))
				} else if fileInfo != nil {
					audioData, err = b.downloadFile(ctx, fileInfo.FilePath, 0)
					if err != nil {
						log.Printf("[telegram] failed to download audio: %v", notify.RedactWebhookURLInError(err))
					} else {
						audioMimeType = "audio/mpeg"
						if u.Message.Audio.MimeType != "" {
							audioMimeType = u.Message.Audio.MimeType
						}
					}
				}
			}
			if len(audioData) > maxAudioBytes {
				log.Printf("[telegram] audio %d bytes exceeds %d cap, skipping", len(audioData), maxAudioBytes)
				audioData = nil
			}
			// Prepare attachments if we have photo or audio data
			var attachments []gateway.Attachment
			if len(photoData) > 0 {
				attachments = []gateway.Attachment{{
					Type:     "image",
					Data:     base64.StdEncoding.EncodeToString(photoData),
					MIMEType: mimeType,
				}}
			}
			if len(audioData) > 0 {
				attachments = append(attachments, gateway.Attachment{
					Type:     "audio",
					Data:     base64.StdEncoding.EncodeToString(audioData),
					MIMEType: audioMimeType,
				})
			}

			// Group info
			isGroup := u.Message.Chat.Type == "group" || u.Message.Chat.Type == "supergroup" || u.Message.Chat.Type == "channel"
			groupID := ""
			if isGroup {
				groupID = strconv.FormatInt(u.Message.Chat.ID, 10)
			}

			// Process file attachments (documents). The note carries the
			// conversation identity so the file lands in the same
			// per-conversation sandbox partition the agent's file_* tools
			// are confined to.
			msgCtx := gateway.MsgContext{
				Gateway:    "telegram",
				ExternalID: strconv.FormatInt(u.Message.From.ID, 10),
				GroupID:    groupID,
				IsGroup:    isGroup,
			}
			var parts []string
			// Standalone messages carry their content in Text; media
			// (documents, photos, voice/audio sent as files) carries it
			// in Caption. A message has one or the other, never both.
			content := u.Message.Text
			if content == "" {
				content = u.Message.Caption
			}
			// Mention/reply gating input (issue #560): detect whether the
			// message addresses the bot and strip the @mention token so
			// the prompt doesn't carry "@bot" noise. Detection runs
			// against the resolved content so mentions in media captions
			// count. If startup getMe failed, retry lazily (throttled) so
			// a transient error doesn't silence groups until restart.
			if isGroup {
				b.ensureIdentity(ctx)
			}
			mentioned := mentionsBot(u.Message, content, b.botUsername, b.botID)
			if mentioned {
				content = stripBotMentions(content, b.botUsername)
			}
			// Guard against an unresolved identity: messages without a
			// from field (channel posts, anonymous-admin posts) decode
			// to From.ID == 0, so comparing against an unresolved botID
			// of 0 would treat them as replies-to-bot and falsely turn a
			// passive group message into a full agent turn.
			repliesToBot := b.botID != 0 &&
				u.Message.ReplyToMessage != nil &&
				u.Message.ReplyToMessage.From.ID == b.botID
			if content != "" {
				parts = append(parts, content)
			}
			if note := b.ingestPhoto(msgCtx, photoData, mimeType, photoName); note != "" {
				parts = append(parts, note)
			}
			if note := b.ingestDocument(ctx, msgCtx, u.Message.Document); note != "" {
				parts = append(parts, note)
			}

			msg := gateway.Message{
				Gateway:      "telegram",
				ExternalID:   msgCtx.ExternalID,
				Text:         strings.Join(parts, "\n\n"),
				DisplayName:  displayName,
				GroupID:      groupID,
				IsGroup:      isGroup,
				Attachments:  attachments,
				MentionsBot:  mentioned,
				RepliesToBot: repliesToBot,
			}

			// Typing indicator. Telegram's chat action expires after ~5s,
			// so we refresh every 4s for the duration of agent processing.
			// Per UX commitment §11: never silent failure — show the user
			// Butler is working rather than letting a 20-30s LLM call look
			// like a hung bot.
			stopTyping := make(chan struct{})
			go func(chatID int64) {
				select {
				case <-ctx.Done():
					return
				default:
				}
				if err := b.sendChatAction(ctx, chatID, "typing"); err != nil {
					log.Printf("[telegram] typing indicator: %v", notify.RedactWebhookURLInError(err))
				}
				t := time.NewTicker(4 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-stopTyping:
						return
					case <-t.C:
						if err := b.sendChatAction(ctx, chatID, "typing"); err != nil {
							log.Printf("[telegram] typing indicator: %v", notify.RedactWebhookURLInError(err))
						}
					}
				}
			}(u.Message.Chat.ID)

			reply := handleMsg(ctx, msg)
			close(stopTyping)

			// Skip whitespace-only replies — both platforms reject empty
			// messages with a 4xx, leaving the user with no visible feedback.
			// The agent layer now substitutes a fallback for empty LLM
			// output (see internal/agent/agent.go) so this should be rare,
			// but keep the guard as defense in depth.
			if strings.TrimSpace(reply.Text) == "" {
				continue
			}

			// Normalize for chat-gateway rendering: strip <br> tags, convert
			// markdown tables to bullet lists, collapse excess blank lines.
			// Code blocks (triple-backtick fences) are preserved verbatim.
			text := gateway.NormalizeReplyForChatGateway(reply.Text)

			// Chunk BEFORE HTML conversion. Chunking on rendered HTML can
			// split an opening tag from its closing tag across chunks (e.g.
			// "<b>... " in chunk N and "...</b>" in chunk N+1) — Telegram's
			// strict HTML parser rejects malformed messages with 400. By
			// chunking on the markdown source first and converting each
			// chunk independently, tag pairs stay within a single chunk.
			//
			// Chunk budget is a touch under the 4096-byte API limit so the
			// expansion of "**" → "<b></b>" (-1 byte) and "`" → "<code>...</code>"
			// (+10 bytes) doesn't push a chunk over.
			const chunkBudget = 3800
			for _, raw := range gateway.ChunkMessage(text, chunkBudget) {
				chunk := markdownToTelegramHTML(raw)
				if err := b.sendMessage(ctx, u.Message.Chat.ID, chunk); err != nil {
					log.Printf("[telegram] send error: %v", notify.RedactWebhookURLInError(err))
					break
				}
			}
		}
	}
}

type tgUpdate struct {
	UpdateID int        `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	Chat           tgChat      `json:"chat"`
	From           tgUser      `json:"from"`
	Text           string      `json:"text"`
	Caption        string      `json:"caption,omitempty"`
	Photo          []tgPhoto   `json:"photo,omitempty"`
	Voice          *tgVoice    `json:"voice,omitempty"`
	Audio          *tgAudio    `json:"audio,omitempty"`
	Document       *tgDocument `json:"document,omitempty"`
	Entities       []tgEntity  `json:"entities,omitempty"`
	ReplyToMessage *tgMessage  `json:"reply_to_message,omitempty"`
}

// tgEntity is a Telegram message entity. Only the fields needed for
// mention detection are decoded (issue #560).
type tgEntity struct {
	Type   string  `json:"type"`
	Offset int     `json:"offset"`
	Length int     `json:"length"`
	User   *tgUser `json:"user,omitempty"`
}

// tgDocument represents a generic file attached to a Telegram message
// (documents, and media sent as files). The bot downloads it via getFile
// and persists it into the sandbox so the agent's file_* tools can read it.
type tgDocument struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	FileSize     int    `json:"file_size,omitempty"`
	FileName     string `json:"file_name,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
}

// tgMimeExtensions maps common Telegram document MIME types to file
// extensions, used only when Telegram delivers a document without a
// file_name (the note the agent sees should still carry a useful name).
var tgMimeExtensions = map[string]string{
	"text/plain":       ".txt",
	"text/markdown":    ".md",
	"text/x-markdown":  ".md",
	"text/csv":         ".csv",
	"text/html":        ".html",
	"application/json": ".json",
	"application/pdf":  ".pdf",
	"application/zip":  ".zip",
	"audio/ogg":        ".ogg",
	"audio/mpeg":       ".mp3",
	"image/jpeg":       ".jpg",
	"image/png":        ".png",
}

// fileNameOrFallback returns the document's filename as reported by
// Telegram, or a name derived from the file unique ID and MIME type when
// no file_name was delivered. The result is only a basename suggestion:
// sandboxpath.WriteAttachment reduces it to its base component anyway.
func (d *tgDocument) fileNameOrFallback() string {
	if d.FileName != "" {
		return d.FileName
	}
	name := "attachment"
	if d.FileUniqueID != "" {
		name = "attachment-" + d.FileUniqueID
	}
	return name + tgMimeExtensions[d.MimeType]
}

// ingestDocument downloads a Telegram document attachment and writes it
// into the sandbox partition resolved from msgCtx (see
// internal/sandboxpath), returning a "Saved attachment: X" note for the
// agent message text. When a document was received but cannot be persisted
// (sandbox not configured, size cap, fetch or write failure) it returns a
// short honest rejection note instead of "" so a document-only message
// never becomes an empty turn pushed through the policy pipeline; every
// rejection is also logged. "" is returned only when there is no document.
func (b *Bot) ingestDocument(ctx context.Context, msgCtx gateway.MsgContext, doc *tgDocument) string {
	if doc == nil || doc.FileID == "" {
		return ""
	}
	name := doc.fileNameOrFallback()
	if b.sandboxRoot == "" {
		log.Printf("[telegram] document %q received but no sandbox root configured; not saved", name)
		return "Received a document, but it could not be saved: no file sandbox is configured on this server."
	}
	if doc.FileSize > maxDocumentBytes {
		log.Printf("[telegram] document %q: %d bytes exceeds %d cap, skipping", name, doc.FileSize, maxDocumentBytes)
		return documentTooLargeNote
	}
	fileInfo, err := b.getFile(ctx, doc.FileID)
	if err != nil {
		log.Printf("[telegram] failed to get document file info for %q: %v", name, notify.RedactWebhookURLInError(err))
		return "Received a document, but it could not be fetched from Telegram."
	}
	if fileInfo == nil {
		return "Received a document, but it could not be fetched from Telegram."
	}
	if fileInfo.FileSize > maxDocumentBytes {
		log.Printf("[telegram] document %q: %d bytes exceeds %d cap, skipping", name, fileInfo.FileSize, maxDocumentBytes)
		return documentTooLargeNote
	}
	data, err := b.downloadFile(ctx, fileInfo.FilePath, maxDocumentBytes)
	if err != nil {
		log.Printf("[telegram] failed to download document %q: %v", name, err)
		return "Received a document, but it could not be fetched from Telegram."
	}
	if int64(len(data)) > maxDocumentBytes {
		log.Printf("[telegram] document %q: %d bytes exceeds %d cap, skipping", name, len(data), maxDocumentBytes)
		return documentTooLargeNote
	}
	root, err := sandboxpath.EffectiveRoot(b.sandboxRoot, b.sandboxScope, msgCtx)
	if err != nil {
		log.Printf("[telegram] cannot resolve sandbox root for attachment: %v", err)
		return "Received a document, but it could not be saved to the sandbox."
	}
	relPath, err := sandboxpath.WriteAttachment(root, name, data)
	if err != nil {
		log.Printf("[telegram] failed to write document to sandbox: %v", err)
		return "Received a document, but it could not be saved to the sandbox."
	}
	return "Saved attachment: " + relPath
}

// ingestPhoto persists a validated inbound Telegram photo — the same bytes
// forwarded as the base64 vision attachment — into the sandbox partition
// resolved from msgCtx (see internal/sandboxpath), returning a
// "Saved attachment: X" note so image-editing and video tools can receive
// the image via a local file path. Vision forwarding is independent of this
// persistence: sandbox failures are logged and yield "" so the photo still
// reaches the agent as a vision attachment. "" is also returned when no
// photo was forwarded or no sandbox root is configured.
func (b *Bot) ingestPhoto(msgCtx gateway.MsgContext, data []byte, mime string, name string) string {
	if len(data) == 0 || b.sandboxRoot == "" {
		return ""
	}
	name = safePhotoName(name, mime)
	root, err := sandboxpath.EffectiveRoot(b.sandboxRoot, b.sandboxScope, msgCtx)
	if err != nil {
		log.Printf("[telegram] cannot resolve sandbox root for photo: %v", err)
		return ""
	}
	relPath, err := sandboxpath.WriteAttachment(root, name, data)
	if err != nil {
		log.Printf("[telegram] failed to write photo to sandbox: %v", err)
		return ""
	}
	return "Saved attachment: " + relPath
}

// safePhotoName picks the filename to persist a photo under. The Telegram
// file path's base name is trusted only when its extension matches the
// validated MIME type's extension; otherwise a name derived from that MIME
// type is returned. This keeps the saved file's extension truthful about its
// image content even if a file path ever carried a mismatched or missing
// extension, mirroring the Discord gateway's image naming.
func safePhotoName(name, mime string) string {
	if name != "" {
		if ext := tgMimeExtensions[mime]; ext != "" && strings.EqualFold(filepath.Ext(name), ext) {
			return name
		}
	}
	return "image" + photoExtensionForMIME(mime)
}

// photoExtensionForMIME maps a photo MIME type to the filename extension
// used for derived sandbox names, reusing the document MIME table so derived
// names stay consistent. Telegram photos resolve to jpeg or png; unknown
// types fall back to .jpg.
func photoExtensionForMIME(mime string) string {
	if ext := tgMimeExtensions[mime]; ext != "" {
		return ext
	}
	return ".jpg"
}

// tgVoice represents a Telegram voice note (OGG/Opus). Voice notes are
// short audio recordings that arrive as a single file_id the bot must
// download via getFile.
type tgVoice struct {
	FileID   string `json:"file_id"`
	FileSize int    `json:"file_size,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// tgAudio represents a Telegram general audio file attached to a message.
type tgAudio struct {
	FileID   string `json:"file_id"`
	FileSize int    `json:"file_size,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// shouldSkipUpdate reports whether a Telegram message should be skipped by
// the polling loop. Messages with neither text nor media carry no content
// the agent can act on and are skipped. Messages that carry a photo but no
// caption text are kept so the agent can build multimodal ContentParts from
// the attachment alone. Voice notes, audio files, and document attachments
// are likewise kept so they reach the agent (transcription / sandbox
// persistence) even without caption text. A nil message is always skipped.
func shouldSkipUpdate(msg *tgMessage) bool {
	if msg == nil {
		return true
	}
	return msg.Text == "" && msg.Caption == "" && len(msg.Photo) == 0 && msg.Voice == nil && msg.Audio == nil && msg.Document == nil
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private, group, supergroup, channel
}

type tgUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

// tgPhoto represents a photo size.
type tgPhoto struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FileSize     int    `json:"file_size,omitempty"`
}

func (b *Bot) getUpdates(ctx context.Context, offset int) ([]tgUpdate, error) {
	u := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=30", b.endpoint, b.token, offset)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("polling: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var result struct {
		OK     bool       `json:"ok"`
		Result []tgUpdate `json:"result"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}
	if !result.OK {
		return nil, fmt.Errorf("telegram API error: %s", string(body))
	}
	return result.Result, nil
}

func (b *Bot) sendMessage(ctx context.Context, chatID int64, text string) error {
	u := fmt.Sprintf("%s/bot%s/sendMessage", b.endpoint, b.token)
	jsonBody, err := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "HTML",
	})
	if err != nil {
		return fmt.Errorf("marshaling send body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("creating send request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("sending message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		// A 404, or the 400 "chat not found" the Bot API returns for an
		// unknown/removed chat id, means the destination no longer exists:
		// surface it as an invalid chat so callers (e.g. the reminder
		// scheduler) fast-path it instead of burning bounded retries.
		if isStaleChat(resp.StatusCode, tgAPIErrorDescription(body)) {
			return &gateway.InvalidChatError{
				Gateway: "telegram",
				ChatID:  strconv.FormatInt(chatID, 10),
				Cause:   fmt.Errorf("telegram send error %d: %s", resp.StatusCode, string(body)),
			}
		}
		return fmt.Errorf("telegram send error %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// isStaleChat reports whether a Telegram Bot API send failure means the
// destination no longer exists: a 404, or the 400 "chat not found" error the
// API returns for an unknown or removed chat id. Retrying such a target is
// pointless — callers fast-path it (gateway.ErrInvalidChat) instead of
// hammering the API.
func isStaleChat(status int, description string) bool {
	if status == http.StatusNotFound {
		return true
	}
	return status == http.StatusBadRequest && strings.Contains(description, "chat not found")
}

// tgAPIErrorDescription extracts the Bot API error description from a
// response body like {"ok":false,"error_code":400,"description":"Bad Request:
// chat not found"}. Returns "" when the body is not such an error.
func tgAPIErrorDescription(body []byte) string {
	var apiErr struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(body, &apiErr); err != nil {
		return ""
	}
	return apiErr.Description
}

// Send implements gateway.Sender for outbound messages (e.g., reminders).
func (b *Bot) Send(ctx context.Context, chatID string, text string) error {
	// chatID for Telegram can be a user ID or group chat ID (as string)
	// Convert to int64 for the API
	var id int64
	if _, err := fmt.Sscanf(chatID, "%d", &id); err != nil {
		return fmt.Errorf("invalid telegram chat_id %q: %w", chatID, err)
	}

	// Chunk and normalize the message like the inbound handler does
	const chunkBudget = 3800
	for _, raw := range gateway.ChunkMessage(text, chunkBudget) {
		chunk := markdownToTelegramHTML(raw)
		if err := b.sendMessage(ctx, id, chunk); err != nil {
			return err
		}
	}
	return nil
}

// SendFile implements gateway.FileSender: it delivers a file attachment to
// the requester's current conversation via the Bot API sendDocument method.
// In a group conversation (dest.GroupID set) the file is posted to the group
// chat — the bot is already a member there since the user messaged it in that
// chat. In a DM it posts to the user's chat. The caption is optional and
// capped at Telegram's 1024-character limit.
func (b *Bot) SendFile(ctx context.Context, dest gateway.OutboundDestination, file gateway.OutboundFile, caption string) error {
	chatID := dest.GroupID
	if chatID == "" {
		chatID = dest.ExternalID
	}
	if _, err := strconv.ParseInt(chatID, 10, 64); err != nil {
		return fmt.Errorf("invalid telegram chat_id %q: %w", chatID, err)
	}
	if n := utf8.RuneCountInString(caption); n > maxTelegramCaptionChars {
		return fmt.Errorf("send_file: caption is %d characters, above Telegram's %d-character limit — shorten it and retry", n, maxTelegramCaptionChars)
	}
	// Upload under the basename: path components must never leak into the
	// filename presented to the platform.
	name := filepath.Base(file.Name)
	if file.Name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid telegram filename %q", file.Name)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("chat_id", chatID); err != nil {
		return fmt.Errorf("building sendDocument form: %w", err)
	}
	if caption != "" {
		if err := mw.WriteField("caption", caption); err != nil {
			return fmt.Errorf("building sendDocument form: %w", err)
		}
	}
	part, err := mw.CreateFormFile("document", name)
	if err != nil {
		return fmt.Errorf("building sendDocument form: %w", err)
	}
	if _, err := part.Write(file.Data); err != nil {
		return fmt.Errorf("building sendDocument form: %w", err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("building sendDocument form: %w", err)
	}

	u := fmt.Sprintf("%s/bot%s/sendDocument", b.endpoint, b.token)
	req, err := http.NewRequestWithContext(ctx, "POST", u, &body)
	if err != nil {
		return fmt.Errorf("creating sendDocument request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := b.client.Do(req)
	if err != nil {
		return notify.RedactWebhookURLInError(fmt.Errorf("sending document: %w", err))
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		// Same stale-chat fast-path as sendMessage: a 404, or the 400
		// "chat not found" for an unknown/removed chat, means the destination
		// is gone so callers fast-path it instead of burning retries.
		if isStaleChat(resp.StatusCode, tgAPIErrorDescription(respBody)) {
			return &gateway.InvalidChatError{
				Gateway: "telegram",
				ChatID:  chatID,
				Cause:   fmt.Errorf("telegram sendDocument error %d: %s", resp.StatusCode, respBody),
			}
		}
		return fmt.Errorf("telegram sendDocument error %d: %s", resp.StatusCode, respBody)
	}
	var apiResult struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(respBody, &apiResult); err != nil {
		return fmt.Errorf("parsing sendDocument response: %w", err)
	}
	if !apiResult.OK {
		return fmt.Errorf("telegram sendDocument API error: %s", apiResult.Description)
	}
	return nil
}

// sendChatAction posts a sendChatAction call to show "Butler is typing..."
// in the Telegram client. Best-effort — errors are not surfaced (the
// caller wants the typing UX, not a hard dependency on it).
func (b *Bot) sendChatAction(ctx context.Context, chatID int64, action string) error {
	u := fmt.Sprintf("%s/bot%s/sendChatAction", b.endpoint, b.token)
	body, err := json.Marshal(map[string]any{
		"chat_id": chatID,
		"action":  action,
	})
	if err != nil {
		return fmt.Errorf("marshaling chat action: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating chat action request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("sending chat action: %w", err)
	}
	resp.Body.Close()
	return nil
}

// getFile retrieves file information from the Telegram Bot API.
func (b *Bot) getFile(ctx context.Context, fileID string) (*tgFile, error) {
	u := fmt.Sprintf("%s/bot%s/getFile?file_id=%s", b.endpoint, b.token, fileID)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("creating getFile request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getFile request failed: %w", err)
	}
	defer resp.Body.Close()

	var body []byte

	if resp.StatusCode != http.StatusOK {
		body, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("reading getFile response body: %w", err)
		}
		return nil, fmt.Errorf("telegram getFile error %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		OK     bool    `json:"ok"`
		Result *tgFile `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("parsing getFile response: %w", err)
	}

	if !result.OK {
		return nil, fmt.Errorf("telegram API error: %s", string(body))
	}

	return result.Result, nil
}

// downloadFile downloads a file from the Telegram Bot API. When maxSize > 0
// the response is streamed through an io.LimitReader capped at maxSize+1
// bytes, so an oversized (or size-underreported) payload aborts early
// instead of being fully buffered; maxSize <= 0 means unlimited.
func (b *Bot) downloadFile(ctx context.Context, filePath string, maxSize int64) ([]byte, error) {
	u := fmt.Sprintf("%s/file/bot%s/%s", b.endpoint, b.token, filePath)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("creating downloadFile request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloadFile request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("telegram downloadFile error %d: %s", resp.StatusCode, string(body))
	}

	var reader io.Reader = resp.Body
	if maxSize > 0 {
		reader = io.LimitReader(resp.Body, maxSize+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("reading downloadFile body: %w", err)
	}
	if maxSize > 0 && int64(len(data)) > maxSize {
		return nil, fmt.Errorf("file size exceeds %d byte limit", maxSize)
	}
	return data, nil
}

// tgFile represents a file ready for download from Telegram.
type tgFile struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int    `json:"file_size,omitempty"`
	FilePath     string `json:"file_path"`
}
