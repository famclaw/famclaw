// Package telegram provides a Telegram Bot API gateway for FamClaw.
// Uses long-polling — no webhook required, works behind NAT/RPi.
package telegram

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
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
	"github.com/famclaw/famclaw/internal/notify"
	"golang.org/x/image/draw"
)

const maxImageBytes = 5 * 1024 * 1024  // 5MB cap (RPi-friendly)
const maxImageWidth = 1280             // Maximum width in pixels (preserve aspect ratio)
const maxImageHeight = 720             // Maximum height in pixels (preserve aspect ratio)
const maxAudioBytes = 25 * 1024 * 1024 // 25MB cap (matches transcription max_bytes default)

// maxTelegramCaptionChars is Telegram's caption limit for sendDocument and
// friends (1024 characters). An over-long caption is rejected locally with an
// actionable error instead of failing at the Telegram API.
const maxTelegramCaptionChars = 1024

// Bot is a Telegram gateway using the Bot API with long-polling.
type Bot struct {
	token    string
	endpoint string // Bot API base URL (defaults to https://api.telegram.org)
	client   *http.Client
}

// defaultEndpoint is the public Telegram Bot API host.
const defaultEndpoint = "https://api.telegram.org"

// New creates a Telegram bot with the given token.
func New(token string) *Bot {
	return &Bot{
		token:    token,
		endpoint: defaultEndpoint,
		client: &http.Client{
			Timeout: 60 * time.Second, // long-poll timeout
		},
	}
}

func (b *Bot) Name() string { return "telegram" }

// Start begins long-polling for updates. Blocks until ctx is cancelled.
func (b *Bot) Start(ctx context.Context, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) error {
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
			if u.Message.Photo != nil && len(u.Message.Photo) > 0 {
				// Get the largest photo (last one in the array)
				photoSize := u.Message.Photo[len(u.Message.Photo)-1]

				// Download the photo file
				fileInfo, err := b.getFile(ctx, photoSize.FileID)
				if err != nil {
					log.Printf("[telegram] failed to get file info: %v", err)
				} else if fileInfo != nil {
					// Download the actual file data
					origData, err := b.downloadFile(ctx, fileInfo.FilePath)
					if err != nil {
						log.Printf("[telegram] failed to download file: %v", err)
					} else {
						// Resize image if needed
						resizedData, err := resizeImageToConstraints(origData)
						if err != nil {
							log.Printf("[telegram] failed to resize image: %v", err)
							photoData = origData
						} else {
							// Check if we actually resized
							if len(resizedData) != len(origData) || !bytes.Equal(resizedData, origData) {
								// We resized, so set mimeType to JPEG
								mimeType = "image/jpeg"
							} else {
								// We did not resize, so determine MIME type from file extension
								if strings.HasSuffix(strings.ToLower(fileInfo.FilePath), ".png") {
									mimeType = "image/png"
								} else {
									mimeType = "image/jpeg"
								}
							}
							photoData = resizedData
						}
					}
					// Check the size after potential resize
					if len(photoData) > maxImageBytes {
						log.Printf("[telegram] image %d bytes exceeds %d cap, falling back to original", len(photoData), maxImageBytes)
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
					log.Printf("[telegram] failed to get voice file info: %v", err)
				} else if fileInfo != nil {
					voiceData, err := b.downloadFile(ctx, fileInfo.FilePath)
					if err != nil {
						log.Printf("[telegram] failed to download voice: %v", err)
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
					log.Printf("[telegram] failed to get audio file info: %v", err)
				} else if fileInfo != nil {
					audioData, err = b.downloadFile(ctx, fileInfo.FilePath)
					if err != nil {
						log.Printf("[telegram] failed to download audio: %v", err)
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

			// Group info (moved after photo processing to maintain variable scope)
			isGroup := u.Message.Chat.Type == "group" || u.Message.Chat.Type == "supergroup" || u.Message.Chat.Type == "channel"
			groupID := ""
			if isGroup {
				groupID = strconv.FormatInt(u.Message.Chat.ID, 10)
			}
			msg := gateway.Message{
				Gateway:     "telegram",
				ExternalID:  strconv.FormatInt(u.Message.From.ID, 10),
				Text:        u.Message.Text,
				DisplayName: displayName,
				GroupID:     groupID,
				IsGroup:     isGroup,
				Attachments: attachments,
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
	Chat  tgChat    `json:"chat"`
	From  tgUser    `json:"from"`
	Text  string    `json:"text"`
	Photo []tgPhoto `json:"photo,omitempty"`
	Voice *tgVoice  `json:"voice,omitempty"`
	Audio *tgAudio  `json:"audio,omitempty"`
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
// the polling loop. Messages with neither text nor a photo carry no content
// the agent can act on and are skipped. Messages that carry a photo but no
// caption text are kept so the agent can build multimodal ContentParts from
// the attachment alone. Voice notes and audio files are likewise kept so they
// can be transcribed into text before the policy gates. A nil message is
// always skipped.
func shouldSkipUpdate(msg *tgMessage) bool {
	if msg == nil {
		return true
	}
	return msg.Text == "" && len(msg.Photo) == 0 && msg.Voice == nil && msg.Audio == nil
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
	if _, err := fmt.Sscanf(chatID, "%d", new(int64)); err != nil {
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

// downloadFile downloads a file from the Telegram Bot API.
func (b *Bot) downloadFile(ctx context.Context, filePath string) ([]byte, error) {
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

	return io.ReadAll(resp.Body)
}

// tgFile represents a file ready for download from Telegram.
type tgFile struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int    `json:"file_size,omitempty"`
	FilePath     string `json:"file_path"`
}

// resizeImageToConstraints resizes an image to fit within 1280x720 while preserving aspect ratio.
// Returns the image data in the same format as the input.
// For unsupported image formats, passes through the original data unchanged.
func resizeImageToConstraints(imageData []byte) ([]byte, error) {
	// Try to decode the image to determine if we can process it
	img, imgFormat, err := image.Decode(bytes.NewReader(imageData))
	if err != nil {
		// If we can't decode the image, pass through unchanged
		return imageData, nil
	}

	// Check if we support the format - only JPEG and PNG are supported for resizing
	// Other formats like GIF/WebP will be passed through unchanged
	if imgFormat != "jpeg" && imgFormat != "png" {
		// Unsupported format, pass through unchanged
		return imageData, nil
	}

	// Get original dimensions
	bounds := img.Bounds()
	origWidth := bounds.Dx()
	origHeight := bounds.Dy()

	// Calculate new dimensions preserving aspect ratio
	var newWidth, newHeight int
	if origWidth > maxImageWidth || origHeight > maxImageHeight {
		// Needs scaling
		// Calculate scale factors for both dimensions
		widthScale := float64(maxImageWidth) / float64(origWidth)
		heightScale := float64(maxImageHeight) / float64(origHeight)

		// Use the smaller scale to ensure both dimensions fit within constraints
		scale := widthScale
		if heightScale < widthScale {
			scale = heightScale
		}

		// Calculate new dimensions
		newWidth = int(float64(origWidth) * scale)
		newHeight = int(float64(origHeight) * scale)
	} else {
		// Already within limits
		newWidth = origWidth
		newHeight = origHeight
	}

	// Ensure we don't go below 1 pixel
	if newWidth < 1 {
		newWidth = 1
	}
	if newHeight < 1 {
		newHeight = 1
	}

	var resized image.Image
	if newWidth == origWidth && newHeight == origHeight {
		// No scaling needed, use original
		resized = img
	} else {
		// Create a new image with the target dimensions
		resizedImg := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))
		// Scale the image using Catmull-Rom resampling
		draw.CatmullRom.Scale(resizedImg, resizedImg.Bounds(), img, img.Bounds(), draw.Over, nil)
		resized = resizedImg
	}

	// Encode in the same format as the input
	var buf bytes.Buffer
	if imgFormat == "png" {
		// For PNG, preserve transparency
		err = png.Encode(&buf, resized)
	} else {
		// For JPEG, encode with quality
		err = jpeg.Encode(&buf, resized, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		return nil, fmt.Errorf("encoding image: %w", err)
	}

	return buf.Bytes(), nil
}
