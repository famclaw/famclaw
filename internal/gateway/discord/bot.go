// Package discord provides a Discord gateway for FamClaw using discordgo.
package discord

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/imageutil"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/sandboxpath"
)

// wrapInvalidChat upgrades a discordgo REST 404 (channel or user no longer
// exists) into gateway.InvalidChatError so callers can fast-path a
// permanently-dead target instead of retrying it. Non-404 errors pass
// through unchanged. chatID is the identifier the caller passed to Send
// (user id for DMs, channel id for groups).
func wrapInvalidChat(chatID string, err error) error {
	var re *discordgo.RESTError
	if errors.As(err, &re) && re.Response != nil && re.Response.StatusCode == http.StatusNotFound {
		return &gateway.InvalidChatError{
			Gateway: "discord",
			ChatID:  chatID,
			Cause:   err,
		}
	}
	return err
}

// mimeToExtensions maps MIME types to allowed file extensions.
var mimeToExtensions = map[string][]string{
	"image/jpeg": {`.jpg`, `.jpeg`},
	"image/jpg":  {`.jpg`, `.jpeg`},
	"image/png":  {`.png`},
	"image/gif":  {`.gif`},
	"image/webp": {`.webp`},
	"audio/ogg":  {`.ogg`},
	"audio/mpeg": {`.mp3`, `.mpga`},
	"audio/mp3":  {`.mp3`},
	"audio/wav":  {`.wav`, `.wave`},
	"audio/webm": {`.webm`},
	"audio/opus": {`.opus`},
	"audio/mp4":  {`.m4a`, `.mp4`},
	"text/plain": {`.txt`},
	// Discord reports .md uploads as text/markdown (with the legacy
	// text/x-markdown variant); the sibling text types were missing too.
	"text/markdown":    {`.md`, `.markdown`},
	"text/x-markdown":  {`.md`, `.markdown`},
	"text/html":        {`.html`, `.htm`},
	"text/csv":         {`.csv`},
	"application/json": {`.json`},
	"application/pdf":  {`.pdf`},
	"application/zip":  {`.zip`},
	// Add more as needed
}

// maxAudioBytes is the maximum size in bytes for an audio attachment
// (25MB — matches the transcription max_bytes default).
const maxAudioBytes = 25 * 1024 * 1024

// maxInboundImageBytes is the largest inbound image we download in order to
// downscale it before sending to the LLM (25MB, matching the audio cap).
// Images that still exceed imageutil.MaxImageBytes after downscaling are
// skipped — mirroring the Telegram gateway's resize-then-cap flow.
const maxInboundImageBytes = 25 * 1024 * 1024

// maxOutboundFileNameBytes is Discord's limit on upload filenames.
const maxOutboundFileNameBytes = 100

// validateMIMEExtension checks that the file extension matches the MIME type.
func validateMIMEExtension(mimeType string, fileName string) error {
	exts, ok := mimeToExtensions[mimeType]
	if !ok {
		// If we don't know the MIME type, we cannot validate.
		// For security, we treat unknown MIME types as invalid.
		return fmt.Errorf("unsupported MIME type: %s", mimeType)
	}
	ext := strings.ToLower(filepath.Ext(fileName))
	for _, allowed := range exts {
		if ext == allowed {
			return nil
		}
	}
	return fmt.Errorf("file extension %q does not match MIME type %s (allowed extensions: %v)", ext, mimeType, exts)
}

// Bot is a Discord gateway.
type Bot struct {
	token       string
	session     *discordgo.Session
	sandboxRoot string
	// sandboxScope selects the partitioning for inbound file attachments:
	// "global" writes into sandboxRoot directly, "" and "conversation"
	// write into the per-conversation partition (see internal/sandboxpath).
	sandboxScope string
	// dmCache caches resolved DM channel IDs by recipient user ID so that
	// proactive deliveries (e.g. reminder retries) don't re-open a DM channel
	// — and burn a rate-limit slot — on every attempt. DM channels are stable
	// for the bot's lifetime; a stale entry (bot removed from the user's DMs)
	// is detected on send failure and invalidated with one retry (see Send).
	dmCache sync.Map
	// idMu guards the lazily resolved bot identity fields below; see
	// ensureIdentity.
	idMu        sync.Mutex
	resolvedID  string
	lastIDRetry time.Time
}

// identityRetryInterval throttles lazy identity retries: a failed
// resolution must not silence group mention detection for the whole
// process lifetime, but a persistently failing endpoint must not be hit
// on every inbound group message either. Mirrors the Telegram gateway.
const identityRetryInterval = 5 * time.Minute

// ensureIdentity returns the bot's own user ID, preferring the session's
// READY state. When state is not populated (ready handler not yet run,
// session resume, state disabled) it falls back to a throttled lazy
// /users/@me lookup, so group mention gating is not silently dead until
// restart. Returns "" while unresolved; mention gating then stays off.
func (b *Bot) ensureIdentity(ctx context.Context, s *discordgo.Session) string {
	if s.State != nil && s.State.User != nil && s.State.User.ID != "" {
		return s.State.User.ID
	}
	b.idMu.Lock()
	if b.resolvedID != "" {
		id := b.resolvedID
		b.idMu.Unlock()
		return id
	}
	if time.Since(b.lastIDRetry) < identityRetryInterval {
		b.idMu.Unlock()
		return ""
	}
	b.lastIDRetry = time.Now()
	b.idMu.Unlock()

	// The REST call runs outside the lock: a slow /users/@me must not
	// serialize every inbound message handler that reaches this path.
	// Concurrent callers may issue duplicate lookups; the first result to
	// land is published and cached under the lock.
	u, err := s.User("@me", discordgo.WithContext(ctx))
	if err != nil || u == nil {
		log.Printf("[discord] getMe: %v — group mention detection disabled", err)
		return ""
	}
	b.idMu.Lock()
	b.resolvedID = u.ID
	b.idMu.Unlock()
	log.Printf("[discord] resolved identity lazily: id=%s", u.ID)
	return u.ID
}

// NewWithSandbox creates a Discord bot with the given token, sandbox base
// root, and sandbox scope ("global" or "conversation"; "" defaults to
// "conversation"). Inbound file and image attachments are written into the
// per-conversation partition so the agent's file_* tools can resolve them.
func NewWithSandbox(token string, sandboxRoot string, sandboxScope string) *Bot {
	return &Bot{token: token, sandboxRoot: sandboxRoot, sandboxScope: sandboxScope}
}

func (b *Bot) Name() string { return "discord" }

// botMentionTokens returns the Discord mention tokens that address the
// user with the given ID: <@ID> and the legacy nickname form <@!ID>.
func botMentionTokens(userID string) []string {
	return []string{"<@!" + userID + ">", "<@" + userID + ">"}
}

// mentionsBot reports whether content contains a mention of the bot.
func mentionsBot(content, botID string) bool {
	if botID == "" {
		return false
	}
	for _, tok := range botMentionTokens(botID) {
		if strings.Contains(content, tok) {
			return true
		}
	}
	return false
}

// stripBotMentions removes every bot mention token from content and
// tidies the whitespace left behind, so the prompt carries the question
// text only (issue #560).
func stripBotMentions(content, botID string) string {
	if botID == "" {
		return content
	}
	// NewReplacer takes old/new PAIRS — each token must map to "" to be
	// deleted (passing tokens alone would replace one token with another).
	// The "token+space" pair consumes exactly the one space left behind
	// by a removed token; runs of spaces elsewhere in the content (pasted
	// code, aligned tables) are preserved verbatim.
	tokens := botMentionTokens(botID)
	pairs := make([]string, 0, len(tokens)*2)
	for _, tok := range tokens {
		pairs = append(pairs, tok+" ", "", tok, "")
	}
	stripped := strings.TrimSpace(strings.NewReplacer(pairs...).Replace(content))
	if stripped == "" {
		// Mention-only message: keep the original content so the turn is
		// never dispatched with empty text.
		return content
	}
	return stripped
}

// Start connects to Discord and listens for messages. Blocks until ctx is cancelled.
func (b *Bot) Start(ctx context.Context, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) error {
	session, err := discordgo.New("Bot " + b.token)
	if err != nil {
		return err
	}

	session.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentsMessageContent
	b.session = session

	session.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		// Resolve the bot's own ID once; lazy REST fallback covers the
		// window where READY state is not populated (issue #560 review).
		botID := b.ensureIdentity(ctx, s)

		// Ignore own messages
		if botID != "" && m.Author.ID == botID {
			return
		}

		displayName := m.Author.GlobalName
		if displayName == "" {
			displayName = m.Author.Username
		}

		isGroup := m.GuildID != ""
		groupID := ""
		if isGroup {
			groupID = m.ChannelID
		}

		// Mention/reply gating input (issue #560): detect whether the
		// message addresses the bot, and strip the mention tokens so the
		// prompt doesn't carry "@bot" noise.
		mentioned := mentionsBot(m.Content, botID)
		content := m.Content
		if mentioned {
			content = stripBotMentions(content, botID)
		}
		repliesToBot := m.ReferencedMessage != nil &&
			m.ReferencedMessage.Author != nil &&
			m.ReferencedMessage.Author.ID == botID

		// Process attachments. msgCtx carries the conversation identity so
		// file attachments land in the same per-conversation sandbox
		// partition the agent's file_* tools are confined to.
		msgCtx := gateway.MsgContext{
			Gateway:    "discord",
			ExternalID: m.Author.ID,
			GroupID:    groupID,
			IsGroup:    isGroup,
		}
		attachments, fileAttachmentNotes := b.processAttachments(ctx, msgCtx, m.Message.Attachments)

		// Construct the message text with file attachment notes
		var parts []string
		var messageText string
		if content != "" {
			parts = append(parts, content)
		}
		if len(fileAttachmentNotes) > 0 {
			parts = append(parts, strings.Join(fileAttachmentNotes, "\n"))
		}
		messageText = strings.Join(parts, "\n\n")

		msg := gateway.Message{
			Gateway:      "discord",
			ExternalID:   m.Author.ID,
			Text:         messageText,
			DisplayName:  displayName,
			GroupID:      groupID,
			IsGroup:      isGroup,
			Attachments:  attachments,
			MentionsBot:  mentioned,
			RepliesToBot: repliesToBot,
		}

		// Typing indicator. Discord's typing state expires after ~10s, so
		// we refresh every 8s for the duration of agent processing. Lets
		// the user see "Butler is typing..." while the LLM thinks, instead
		// of a silent 20-30s wait that looks identical to a hung bot.
		// (UX commitment §11: never silent failure.)
		stopTyping := make(chan struct{})
		go func() {
			// Fire once immediately so the indicator shows up before the
			// first 8s tick.
			_ = s.ChannelTyping(m.ChannelID)
			t := time.NewTicker(8 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-stopTyping:
					return
				case <-t.C:
					_ = s.ChannelTyping(m.ChannelID)
				}
			}
		}()

		reply := handleMsg(ctx, msg)
		close(stopTyping)

		// Skip whitespace-only replies — Discord rejects empty messages.
		// The agent layer now substitutes a fallback for empty LLM output
		// (see internal/agent/agent.go) so this should be rare, but keep
		// the guard as defense in depth.
		if strings.TrimSpace(reply.Text) == "" {
			return
		}

		// Normalize for chat-gateway rendering: strip <br> tags, convert
		// markdown tables to bullet lists, collapse excess blank lines.
		// Code blocks (triple-backtick fences) are preserved verbatim.
		text := gateway.NormalizeReplyForChatGateway(reply.Text)

		// Chunk at Discord's 2000-character message limit. Break on first
		// error so we don't spam if the channel is gone or rate-limited.
		for _, chunk := range gateway.ChunkMessage(text, 2000) {
			if _, err := s.ChannelMessageSend(m.ChannelID, chunk); err != nil {
				log.Printf("[discord] send error: %v", notify.RedactWebhookURLInError(err))
				break
			}
		}
	})

	if err := session.Open(); err != nil {
		return err
	}
	defer session.Close()

	log.Printf("[discord] connected as %s", session.State.User.Username)

	<-ctx.Done()
	return ctx.Err()
}

// processAttachments extracts gateway attachments and file notes from Discord
// message attachments. Images become image attachments and — when a sandbox
// root is configured — are also written into the sandbox root resolved from
// msgCtx (see internal/sandboxpath) so image-editing tools can receive them
// via a local file path. Audio becomes audio attachments (transcribed by the
// agent), and other files are written into the sandbox root if configured.
func (b *Bot) processAttachments(ctx context.Context, msgCtx gateway.MsgContext, discordAttachments []*discordgo.MessageAttachment) ([]gateway.Attachment, []string) {
	var attachments []gateway.Attachment
	var fileAttachmentNotes []string
	if len(discordAttachments) > 0 {
		attachments = make([]gateway.Attachment, 0, len(discordAttachments))
		for _, attachment := range discordAttachments {
			// Check if it's an image attachment
			if strings.HasPrefix(attachment.ContentType, "image/") {
				// Skip absurdly large declared sizes before downloading;
				// anything under the download ceiling gets a chance to be
				// downscaled under imageutil.MaxImageBytes.
				if attachment.Size > maxInboundImageBytes {
					log.Printf("[discord] image %d bytes exceeds %d cap, skipping", attachment.Size, maxInboundImageBytes)
					continue
				}

				// Download image data
				imageData, err := downloadImage(ctx, attachment.URL)
				if err != nil {
					log.Printf("[discord] failed to download image: %v", err)
					continue
				}

				// Downscale to fit the LLM's vision limits, preserving the
				// image format (same flow as the Telegram gateway).
				resizedData, mime, err := imageutil.ResizeImage(imageData, imageutil.MaxImageWidth, imageutil.MaxImageHeight)
				if err != nil {
					if errors.Is(err, imageutil.ErrPixelBudgetExceeded) {
						// Skip explicitly rather than forwarding the
						// full-resolution original: decoding would risk the
						// memory budget, and forwarding would exceed the byte
						// cap and the LLM's vision limits.
						log.Printf("[discord] image exceeds pixel budget, skipping: %v", err)
						continue
					}
					log.Printf("[discord] failed to resize image: %v", err)
					resizedData = imageData
				}
				if len(resizedData) > imageutil.MaxImageBytes {
					// Resizing inflated the payload (or the format cannot be
					// re-encoded); prefer the smaller of the two and skip
					// only when even the smaller exceeds the cap.
					if len(imageData) <= imageutil.MaxImageBytes {
						resizedData = imageData
					} else {
						log.Printf("[discord] image %d bytes exceeds %d cap after resize, skipping", len(resizedData), imageutil.MaxImageBytes)
						continue
					}
				}
				if mime == "" {
					// Passed through unchanged (e.g. GIF/WebP): keep the
					// attachment's declared content type.
					mime = attachment.ContentType
				}

				// Persist the validated image into the conversation sandbox so
				// image-editing and video tools can receive it via a local file
				// path (same WriteAttachment confinement as document files).
				// The vision attachment below is forwarded independently: a
				// sandbox failure is logged and never drops the image.
				if b.sandboxRoot != "" {
					relPath, err := b.saveInboundImage(msgCtx, attachment.Filename, mime, resizedData)
					if err != nil {
						log.Printf("[discord] failed to save image attachment to sandbox: %v", err)
					} else {
						fileAttachmentNotes = append(fileAttachmentNotes, fmt.Sprintf("Saved attachment: %s", relPath))
					}
				}

				// Base64 encode and add to attachments
				attachments = append(attachments, gateway.Attachment{
					Type:     "image",
					Data:     base64.StdEncoding.EncodeToString(resizedData),
					MIMEType: mime,
				})
				continue
			}

			// Check if it's an audio attachment (voice message or audio file)
			if strings.HasPrefix(attachment.ContentType, "audio/") {
				if attachment.Size > maxAudioBytes {
					log.Printf("[discord] audio %d bytes exceeds %d cap, skipping", attachment.Size, maxAudioBytes)
					continue
				}

				audioData, err := downloadFile(ctx, attachment.URL, maxAudioBytes)
				if err != nil {
					log.Printf("[discord] failed to download audio: %v", err)
					continue
				}

				attachments = append(attachments, gateway.Attachment{
					Type:     "audio",
					Data:     base64.StdEncoding.EncodeToString(audioData),
					MIMEType: attachment.ContentType,
				})
				continue
			}

			// Handle non-image, non-audio attachments (files)
			if attachment.Size > maxAudioBytes {
				log.Printf("[discord] file %d bytes exceeds %d cap, skipping", attachment.Size, maxAudioBytes)
				continue
			}

			// Download file data
			fileData, err := downloadFile(ctx, attachment.URL, maxAudioBytes)
			if err != nil {
				log.Printf("[discord] failed to download file: %v", err)
				continue
			}

			// Validate MIME type and extension consistency
			if err := validateMIMEExtension(attachment.ContentType, attachment.Filename); err != nil {
				log.Printf("[discord] attachment MIME-extension mismatch: %v", err)
				continue
			}

			// Write file to sandbox if sandbox is configured. The root is
			// resolved per conversation so the file lands where the agent's
			// file_* tools are confined — writing to the base root directly
			// would make "Saved attachment: X" unresolvable for the model.
			if b.sandboxRoot != "" {
				root, err := sandboxpath.EffectiveRoot(b.sandboxRoot, b.sandboxScope, msgCtx)
				if err != nil {
					log.Printf("[discord] cannot resolve sandbox root for attachment: %v", err)
					continue
				}
				relPath, err := sandboxpath.WriteAttachment(root, attachment.Filename, fileData)
				if err != nil {
					log.Printf("[discord] failed to write file to sandbox: %v", err)
					continue
				}

				// Add note about saved file
				fileAttachmentNotes = append(fileAttachmentNotes, fmt.Sprintf("Saved attachment: %s", relPath))
			}
		}
	}
	return attachments, fileAttachmentNotes
}

// saveInboundImage writes validated inbound image bytes into the sandbox
// partition resolved from msgCtx and returns the root-relative path the
// agent's file_* tools see. The saved name is the attachment's own filename
// only when its extension is verified against the final (post-resize) MIME
// type; otherwise a name derived from that MIME type is used, so a renamed
// upload can never plant a content/extension-mismatched file.
func (b *Bot) saveInboundImage(msgCtx gateway.MsgContext, fileName string, mime string, data []byte) (string, error) {
	fileName = safeImageName(fileName, mime)
	root, err := sandboxpath.EffectiveRoot(b.sandboxRoot, b.sandboxScope, msgCtx)
	if err != nil {
		return "", fmt.Errorf("resolving sandbox root: %w", err)
	}
	relPath, err := sandboxpath.WriteAttachment(root, fileName, data)
	if err != nil {
		return "", fmt.Errorf("writing image to sandbox: %w", err)
	}
	return relPath, nil
}

// safeImageName picks the filename to persist an image under. The
// sender-provided name is trusted only when its extension matches an
// allowed extension for the final MIME type; otherwise a name derived from
// that MIME type is returned. This stops a renamed upload (photo.html,
// photo.sh, photo.exe) from planting a file whose extension lies about its
// image content, which the agent's file_* tools and downstream consumers
// would otherwise trust. An empty name always derives.
func safeImageName(fileName, mime string) string {
	if fileName != "" {
		if exts, known := mimeToExtensions[mime]; known {
			ext := strings.ToLower(filepath.Ext(fileName))
			for _, allowed := range exts {
				if ext == allowed {
					return fileName
				}
			}
		}
	}
	return "image" + imageExtensionForMIME(mime)
}

// imageExtensionForMIME maps a final image MIME type to the filename
// extension used for derived sandbox names, reusing the attachment
// validation table so derived names stay consistent with accepted types.
// Unknown image types fall back to .jpg.
func imageExtensionForMIME(mime string) string {
	if exts, ok := mimeToExtensions[mime]; ok && len(exts) > 0 {
		return exts[0]
	}
	return ".jpg"
}

// Send delivers a message to a Discord user proactively. The channelID passed
// in is the recipient's Discord user ID (the external_id stored in
// gateway_accounts), not a channel ID. Proactive delivery to a user requires
// opening (or reusing) a DM channel — ChannelMessageSend needs a channel ID and
// a bare user ID yields a permanent 404 "Unknown Channel". The resolved DM
// channel ID is cached per user so repeated deliveries (e.g. reminder retries)
// don't re-open the channel each time. A stale cache entry (bot removed from
// the user's DMs) is detected on send failure and retried once with a freshly
// opened channel before giving up.
func (b *Bot) Send(ctx context.Context, channelID string, text string) error {
	if b.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	err := b.postToUserDMChannel(ctx, channelID, func(dm string) error {
		if err := sendChunked(ctx, b.session, dm, text); err != nil {
			return fmt.Errorf("sending discord message to %s: %w", dm, err)
		}
		return nil
	})
	// A 404 that survives the stale-cache recovery means the destination is
	// genuinely gone: mark it as such so callers stop retrying it.
	return wrapInvalidChat(channelID, err)
}

// postToUserDMChannel posts to the user's DM channel with stale-cache
// recovery: if posting to the cached channel fails, the cache entry is
// invalidated and the channel is reopened once. A bot removed from the
// user's DMs is the documented cause — the cached channel then 404s
// permanently, so without this recovery every subsequent delivery to that
// user would fail while inbound messages keep working. Shared by Send and
// SendFile so text and file delivery recover identically.
func (b *Bot) postToUserDMChannel(ctx context.Context, userID string, post func(channelID string) error) error {
	channelID, err := b.dmChannelID(ctx, userID)
	if err != nil {
		return fmt.Errorf("opening discord DM for %s: %w", userID, err)
	}
	if err := post(channelID); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Cached DM channel may be stale (bot removed from the user's DMs).
		// Invalidate and retry once with a fresh channel.
		b.dmCache.Delete(userID)
		channelID, err = b.dmChannelID(ctx, userID)
		if err != nil {
			return fmt.Errorf("reopening discord DM for %s: %w", userID, err)
		}
		return post(channelID)
	}
	return nil
}

// SendFile delivers a file attachment to the requester's current
// conversation. In a group chat (dest.GroupID set) it posts to that
// channel — the bot is already a member there since the user messaged it
// in that channel. In a DM it opens or reuses the user's DM channel
// (dmChannelID) and posts there, mirroring Send.
func (b *Bot) SendFile(ctx context.Context, dest gateway.OutboundDestination, file gateway.OutboundFile, caption string) error {
	if b.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	name := file.Name
	// Name must be a bare filename: no path separators, no dot entries, and
	// within Discord's 100-byte limit. Rejecting (rather than stripping)
	// keeps the contract explicit — callers pass the basename they intend.
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || len(name) > maxOutboundFileNameBytes {
		return fmt.Errorf("invalid discord filename %q", file.Name)
	}
	post := func(channelID string) error {
		if _, err := b.session.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
			Content: caption,
			File:    &discordgo.File{Name: name, Reader: bytes.NewReader(file.Data)},
		}, discordgo.WithContext(ctx)); err != nil {
			return fmt.Errorf("sending discord file to %s: %w", channelID, notify.RedactWebhookURLInError(err))
		}
		return nil
	}
	if dest.GroupID != "" {
		return wrapInvalidChat(dest.GroupID, post(dest.GroupID))
	}
	return wrapInvalidChat(dest.ExternalID, b.postToUserDMChannel(ctx, dest.ExternalID, post))
}

// dmChannelID returns the DM channel ID for the given recipient user ID,
// opening (via UserChannelCreate) and caching it on first use. Caching avoids
// repeated DM-channel creation API calls (and rate-limit slots) across
// reminder retries for the same recipient.
func (b *Bot) dmChannelID(ctx context.Context, userID string) (string, error) {
	if cached, ok := b.dmCache.Load(userID); ok {
		if id, ok := cached.(string); ok {
			return id, nil
		}
	}
	ch, err := b.session.UserChannelCreate(userID, discordgo.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("creating DM channel for %s: %w", userID, err)
	}
	b.dmCache.Store(userID, ch.ID)
	return ch.ID, nil
}

// downloadImage downloads image data from a URL, capping the download at
// maxInboundImageBytes so oversized images can still be downscaled before
// reaching the LLM.
func downloadImage(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	// Set a User-Agent header to avoid being blocked by some servers
	req.Header.Set("User-Agent", "FamClaw/1.0")

	// Use a client with timeout to avoid hanging
	client := &http.Client{
		Timeout: 30 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image download failed with status: %d", resp.StatusCode)
	}

	// Validate Content-Type is an image
	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "image/") {
		return nil, fmt.Errorf("downloaded file is not an image: %s", contentType)
	}

	// Read the image data, bounding the read at the ceiling+1 so a hostile
	// or misbehaving server cannot stream an unbounded body into memory.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInboundImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading image data: %w", err)
	}

	// Validate image size against the download ceiling.
	if int64(len(data)) > maxInboundImageBytes {
		return nil, fmt.Errorf("image exceeds %d byte limit", maxInboundImageBytes)
	}

	return data, nil
}

// downloadFile downloads file data from a URL.
func downloadFile(ctx context.Context, url string, maxSize int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	// Set a User-Agent header to avoid being blocked by some servers
	req.Header.Set("User-Agent", "FamClaw/1.0")

	// Use a client with timeout to avoid hanging
	client := &http.Client{
		Timeout: 30 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading file: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("file download failed with status: %d", resp.StatusCode)
	}

	// Read the file data, bounding the read at maxSize+1 so the cap is
	// enforced while streaming rather than after full buffering.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading file data: %w", err)
	}

	// Validate file size
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("file exceeds %d byte limit", maxSize)
	}

	return data, nil
}
