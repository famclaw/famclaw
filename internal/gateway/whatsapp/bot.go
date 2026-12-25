// Package whatsapp provides a WhatsApp gateway for FamClaw backed by
// whatsmeow. The connection is an outbound WebSocket to WhatsApp's servers —
// no public webhook or static IP required, so it works from an RPi behind
// NAT. Pairing happens by scanning a QR code that is rendered to stderr on
// first start; the resulting session credentials persist in a local SQLite
// store (modernc.org/sqlite, no CGO).
package whatsapp

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/imageutil"
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	_ "modernc.org/sqlite"
)

// waSession is the slice of *whatsmeow.Client this package uses. Declaring it
// as an interface lets tests inject a fake session; *whatsmeow.Client
// satisfies it directly.
type waSession interface {
	IsLoggedIn() bool
	Connect() error
	Disconnect()
	AddEventHandler(handler whatsmeow.EventHandler) uint32
	RemoveEventHandler(id uint32) bool
	GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error)
	SendMessage(ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error
	SendChatPresence(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error
}

// Bot is a WhatsApp gateway. It implements gateway.Gateway and
// gateway.Sender; the sender registry wires Send for proactive delivery
// (reminders, approvals) keyed by the "whatsapp" gateway name.
type Bot struct {
	client waSession
	// container is the whatsmeow session-store handle; Close releases it.
	// Nil in tests that inject a fake session.
	container *sqlstore.Container

	// inFlight tracks per-message handler goroutines so handleEvent can hand
	// each inbound message to its own goroutine without blocking the whatsmeow
	// event dispatcher (which invokes handlers synchronously under a lock).
	inFlight sync.WaitGroup

	// closeMu guards closing: whatsmeow keeps delivering events until
	// Disconnect runs (AFTER the drain), so a message arriving during the
	// drain window could Add on the WaitGroup concurrently with Wait —
	// runtime-documented misuse that panics. handleEvent checks the flag and
	// Adds under the same mutex hold, and Start sets it before draining, so
	// an Add can only ever race a not-yet-blocked Wait (legal) or be gated.
	closeMu sync.Mutex
	closing bool

	// turnSem caps concurrent message turns. Each turn can buffer up to
	// maxAudioBytes of media plus base64 copies; unbounded goroutines on a
	// busy group chat could allocate hundreds of MB on RPi-class targets.
	turnSem chan struct{}

	// device is the paired-device store handle: its ID (set by pairing)
	// identifies the bot's own JID so replies to the bot's messages can be
	// detected in groups (issue #560). Nil in tests that inject a fake
	// session. Read at event time — pairing updates it in place.
	device *store.Device
	// triggerName is the optional configured plain-text group trigger
	// (e.g. "famclaw"): a group message containing it (case-insensitive)
	// counts as a mention. Empty disables name triggering.
	triggerName string

	handlerID  uint32
	registered bool
}

// registerHandler ensures the whatsmeow event handler is registered exactly
// once while a session is up, even when Start is re-entered by the router's
// backoff loop after a pairing timeout. Registering per Start attempt would
// stack N handlers and dispatch every inbound message N times (duplicate LLM
// calls, duplicate replies). The guard is a plain flag, not sync.Once: after
// a clean shutdown removeHandler clears it, so a later Start re-registers
// instead of silently connecting with no handler (dropping every message).
// The server-lifetime ctx is captured in the handler closure — whatsmeow
// handlers receive no context, and storing it on the struct would race with
// in-flight message goroutines when Start is re-entered.
func (b *Bot) registerHandler(ctx context.Context, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) {
	if b.registered {
		return
	}
	b.handlerID = b.client.AddEventHandler(whatsmeow.EventHandler(func(evt any) {
		b.handleEvent(ctx, evt, handleMsg)
	}))
	b.registered = true
}

// removeHandler unregisters the event handler on shutdown, pairing with
// registerHandler. whatsmeow forbids calling RemoveEventHandler from inside
// an event handler (dispatcher deadlock), so this only runs from Start after
// ctx cancellation.
func (b *Bot) removeHandler() {
	if !b.registered {
		return
	}
	b.registered = false
	b.client.RemoveEventHandler(b.handlerID)
}

// sessionDSN builds the modernc.org/sqlite DSN for the session store. The
// mattn-style shorthands (_journal/_timeout/_fk) are understood natively by
// modernc.org/sqlite (see its dsnPick), so no _pragma= translation is needed.
func sessionDSN(storePath string) string {
	return storePath + "?_journal=WAL&_timeout=5000&_fk=true"
}

// New opens (creating if needed) the whatsmeow session store at storePath and
// builds a client for it. The store holds the paired-device credentials; keep
// it on durable storage or the family must re-scan the QR code.
func New(storePath string, triggerName string) (*Bot, error) {
	container, err := sqlstore.New(context.Background(), "sqlite", sessionDSN(storePath), stderrLogger{})
	if err != nil {
		return nil, fmt.Errorf("opening WhatsApp session store: %w", err)
	}
	device, err := container.GetFirstDevice(context.Background())
	if err != nil {
		// The container holds an open SQLite handle; abandoning it here would
		// leak the connection for the process lifetime.
		container.Close()
		return nil, fmt.Errorf("getting WhatsApp device: %w", err)
	}
	client := whatsmeow.NewClient(device, stderrLogger{})
	return &Bot{client: client, container: container, device: device, triggerName: triggerName, turnSem: make(chan struct{}, maxConcurrentTurns)}, nil
}

// Close releases the session-store SQLite handle. Called on graceful shutdown
// after the gateway goroutines have exited. Nil-safe (tests inject fakes).
func (b *Bot) Close() {
	if b.container != nil {
		b.container.Close()
		b.container = nil
	}
}

// Name implements gateway.Gateway.
func (b *Bot) Name() string { return "whatsapp" }

// Start pairs (first run only), connects, and blocks until ctx is cancelled.
// Pairing renders a rotating QR code to stderr; a pairing timeout surfaces as
// an error so the router's backoff loop retries with a fresh code.
func (b *Bot) Start(ctx context.Context, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) error {
	// Re-arm dispatch: a previous clean shutdown latched closing=true, and
	// the router's backoff loop re-enters Start on this same Bot.
	b.closeMu.Lock()
	b.closing = false
	b.closeMu.Unlock()
	b.registerHandler(ctx, handleMsg)
	// Every error return tears the connection down: the router's backoff loop
	// retries Start on this same Bot, and a live connection would both leak a
	// websocket per attempt and make GetQRChannel refuse re-registration
	// (ErrQRAlreadyConnected) while the store still lacks device credentials.
	if !b.client.IsLoggedIn() {
		if err := b.pair(ctx); err != nil {
			b.client.Disconnect()
			return err
		}
	} else if err := b.client.Connect(); err != nil {
		b.client.Disconnect()
		return fmt.Errorf("connecting to WhatsApp: %w", err)
	}
	log.Printf("[whatsapp] connected")
	<-ctx.Done()
	// Latch closing BEFORE draining: whatsmeow still delivers events until
	// Disconnect (after the drain), and an unguarded inFlight.Add concurrent
	// with Wait panics the process. Gated dispatch drops late arrivals —
	// they could not complete a turn before Disconnect anyway.
	b.closeMu.Lock()
	b.closing = true
	b.closeMu.Unlock()
	b.removeHandler()
	b.drainInFlight()
	b.client.Disconnect()
	return nil
}

// shutdownDrainTimeout bounds how long Start waits for in-flight message
// handlers at shutdown. main.go allows 15s for gateway exit; 10s leaves
// margin for the rest of the sequence.
const shutdownDrainTimeout = 10 * time.Second

// messageTurnTimeout bounds a single inbound message turn (media download,
// policy, LLM, reply send) so a wedged download or router call cannot park a
// handler goroutine indefinitely.
const messageTurnTimeout = 5 * time.Minute

// maxConcurrentTurns caps how many inbound message turns run at once. Each
// turn can buffer up to maxAudioBytes (25 MB) of media plus base64 copies,
// so a burst of messages from a busy group must not spawn unbounded media
// buffering; excess arrivals wait in their (tiny) goroutine for a slot.
const maxConcurrentTurns = 4

// drainInFlight waits for per-message handler goroutines spawned by
// handleEvent so Disconnect does not cut an in-progress turn (media
// download, policy, LLM, reply send) off mid-flight. Handler contexts are
// detached from the shutdown signal (see handleEvent) and bounded by
// messageTurnTimeout; the drain wait itself is bounded by
// shutdownDrainTimeout so a wedged handler cannot stall shutdown.
func (b *Bot) drainInFlight() {
	done := make(chan struct{})
	go func() {
		b.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownDrainTimeout):
		log.Printf("[whatsapp] shutdown drain timed out after %s; disconnecting anyway", shutdownDrainTimeout)
	}
}

// pair performs first-run QR pairing: the QR channel must be registered
// before Connect, codes are rendered to stderr as they rotate, and pairing
// completion (or timeout) decides whether Start proceeds.
func (b *Bot) pair(ctx context.Context) error {
	qrChan, err := b.client.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("registering QR channel: %w", err)
	}
	paired := make(chan error, 1)
	// done guarantees the reader goroutine exits on every return path —
	// Connect failure, pairing error, or ctx cancellation — instead of
	// lingering on qrChan until the channel happens to close.
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case item, ok := <-qrChan:
				if !ok {
					paired <- fmt.Errorf("QR channel closed before pairing completed")
					return
				}
				switch {
				case item.Event == whatsmeow.QRChannelEventCode:
					renderQRCode(item.Code)
				case item == whatsmeow.QRChannelSuccess:
					paired <- nil
					return
				default:
					paired <- fmt.Errorf("pairing %s: %v", item.Event, item.Error)
					return
				}
			}
		}
	}()
	defer close(done)
	if err := b.client.Connect(); err != nil {
		return fmt.Errorf("connecting for pairing: %w", err)
	}
	select {
	case err := <-paired:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// renderQRCode prints one QR code to stderr (logs must never touch stdout).
func renderQRCode(code string) {
	qrterminal.GenerateWithConfig(code, qrterminal.Config{
		Writer:     os.Stderr,
		HalfBlocks: true,
		QuietZone:  1,
	})
}

// handleEvent dispatches one whatsmeow event. ctx is the server-lifetime
// context captured at handler registration (whatsmeow handlers receive none).
// Message events feed the router in their own goroutine — whatsmeow invokes
// event handlers synchronously under a lock, so a slow router round trip
// (policy, LLM, tools, media download) handled inline would stall every later
// event on this connection. Lifecycle events are logged; a replaced stream
// means the session was opened elsewhere, so we disconnect rather than fight
// the other device.
func (b *Bot) handleEvent(ctx context.Context, evt any, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) {
	switch e := evt.(type) {
	case *events.Message:
		b.closeMu.Lock()
		if b.closing {
			b.closeMu.Unlock()
			log.Printf("[whatsapp] dropping message received during shutdown drain")
			return
		}
		b.inFlight.Add(1)
		b.closeMu.Unlock()
		go func() {
			defer b.inFlight.Done()
			// Bounded concurrency: at most maxConcurrentTurns turns buffer
			// media at once. Waiting goroutines hold no media; shutdown
			// wakes them via the server-lifetime ctx so queued messages
			// are dropped instead of stalling the drain.
			select {
			case b.turnSem <- struct{}{}:
				defer func() { <-b.turnSem }()
			case <-ctx.Done():
				return
			}
			// WithoutCancel: the server-lifetime ctx is cancelled at shutdown,
			// but an in-progress turn must survive the signal so drainInFlight
			// can let it finish and deliver its reply. The per-message deadline
			// bounds a wedged handler independently of shutdown.
			msgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), messageTurnTimeout)
			defer cancel()
			b.handleMessage(msgCtx, e, handleMsg)
		}()
	case *events.Connected:
		log.Printf("[whatsapp] websocket connected")
	case *events.Disconnected:
		log.Printf("[whatsapp] websocket disconnected")
	case *events.StreamReplaced:
		log.Printf("[whatsapp] stream replaced — session opened on another device; disconnecting")
		b.client.Disconnect()
	}
}

// handleMessage converts one inbound WhatsApp message into a gateway.Message,
// runs it through the router's handler, and delivers the reply back to the
// originating chat.
func (b *Bot) handleMessage(ctx context.Context, e *events.Message, handleMsg func(ctx context.Context, msg gateway.Message) gateway.Reply) {
	if e.IsViewOnce {
		log.Printf("[whatsapp] skipping view-once message from %s", e.Info.Sender.String())
		return
	}
	// Skip on the cheap proto checks BEFORE downloading: own-send echoes and
	// status broadcasts arrive continuously on a linked personal account, and
	// downloading their media only to discard it burns bandwidth and CPU.
	text := extractText(e.Message)
	if shouldSkip(e.Info, text, hasMedia(e.Message)) {
		return
	}
	attachments := b.buildAttachments(ctx, e.Message)
	// Mention/reply gating input (issue #560): the configured trigger name
	// counts as a mention and is stripped from the prompt text; a reply to
	// one of the bot's messages also triggers.
	mentioned := mentionsByTriggerName(text, b.triggerName)
	if mentioned {
		text = stripTriggerName(text, b.triggerName)
	}
	msg := gateway.Message{
		Gateway:      "whatsapp",
		ExternalID:   e.Info.Sender.String(),
		Text:         text,
		DisplayName:  e.Info.PushName,
		Attachments:  attachments,
		MentionsBot:  mentioned,
		RepliesToBot: b.isReplyToBot(e.Message),
	}
	if e.Info.IsGroup {
		msg.IsGroup = true
		msg.GroupID = e.Info.Chat.String()
	}
	b.setTyping(ctx, e.Info.Chat, types.ChatPresenceComposing)
	reply := handleMsg(ctx, msg)
	b.setTyping(ctx, e.Info.Chat, types.ChatPresencePaused)
	if strings.TrimSpace(reply.Text) == "" {
		return
	}
	normalized := gateway.NormalizeReplyForChatGateway(reply.Text)
	for _, chunk := range gateway.ChunkMessage(normalized, chunkBudget) {
		if _, err := b.client.SendMessage(ctx, e.Info.Chat, &waE2E.Message{Conversation: proto.String(chunk)}); err != nil {
			log.Printf("[whatsapp] send error: %v", err)
			break
		}
	}
}

// mentionsByTriggerName reports whether text contains the configured
// trigger name as a standalone token (case-insensitive, word boundaries
// required — trigger "fam" must not match "family"). An empty triggerName
// never matches; only replies to the bot trigger in that case.
func mentionsByTriggerName(text, triggerName string) bool {
	if triggerName == "" {
		return false
	}
	return containsWordFold(text, triggerName)
}

// containsWordFold reports whether needle occurs in haystack as a
// standalone token (case-insensitive), so "famclaw" does not match
// "famclawson" or "the famclaw docs". Matching folds each candidate in
// place instead of lowercasing the whole haystack, so offsets always
// index the original string even when case-folding changes its byte
// length (e.g. "İ").
func containsWordFold(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if !strings.EqualFold(haystack[i:i+len(needle)], needle) {
			continue
		}
		end := i + len(needle)
		leftOK := i == 0 || !isTriggerWordChar(haystack[i-1])
		rightOK := end == len(haystack) || !isTriggerWordChar(haystack[end])
		if leftOK && rightOK {
			return true
		}
	}
	return false
}

// isTriggerWordChar reports whether c continues a word, used as the
// boundary guard for trigger matching.
func isTriggerWordChar(c byte) bool {
	return c == '_' ||
		(c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z')
}

// stripTriggerName removes standalone case-insensitive occurrences of
// triggerName from text and tidies the whitespace left behind, so the
// prompt carries the question text only (issue #560). Tokens embedded
// in longer words ("famclawson") are kept verbatim. Matching folds each
// candidate in place, so offsets always index the original string even
// when case-folding changes its byte length (e.g. "İ").
func stripTriggerName(text, triggerName string) string {
	if triggerName == "" {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		if i+len(triggerName) <= len(text) && strings.EqualFold(text[i:i+len(triggerName)], triggerName) {
			end := i + len(triggerName)
			leftOK := i == 0 || !isTriggerWordChar(text[i-1])
			rightOK := end == len(text) || !isTriggerWordChar(text[end])
			if leftOK && rightOK {
				i = end
				// Consume exactly one space left behind by the removed
				// token; runs of spaces elsewhere in the text (pasted
				// code, aligned tables) are preserved verbatim.
				if i < len(text) && text[i] == ' ' {
					i++
				}
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return strings.TrimSpace(b.String())
}

// isReplyToBot reports whether the message is a reply to one of the bot's
// own messages: WhatsApp delivers replies as extendedTextMessage with a
// contextInfo whose participant is the quoted message's author. Comparing
// that JID against the paired device's JID (user+server, device suffix
// ignored) detects the reply. Without a paired device (test fakes) it is
// false, so group messages stay passive rather than falsely triggering.
func (b *Bot) isReplyToBot(m *waE2E.Message) bool {
	ci := m.GetExtendedTextMessage().GetContextInfo()
	if ci == nil || b.device == nil || b.device.ID.User == "" {
		return false
	}
	return sameUserJID(ci.GetParticipant(), b.device.ID.String())
}

// sameUserJID compares two JID strings by user and server, ignoring the
// device suffix ("1555:someDevice@s.whatsapp.net" == "1555@s.whatsapp.net").
func sameUserJID(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ja, err := types.ParseJID(a)
	if err != nil {
		return false
	}
	jb, err := types.ParseJID(b)
	if err != nil {
		return false
	}
	return ja.User == jb.User && ja.Server == jb.Server
}

// buildAttachments downloads supported media into base64 attachments: images
// join the multimodal path, audio is transcribed by the router before the
// policy gates. The declared FileLength (when present) is checked against the
// cap BEFORE downloading, and downloadCapped re-checks the actual size before
// any blob is read into memory, so an oversized message can neither stall the
// download nor be buffered. Download or size-cap failures drop just that
// attachment — the text (if any) still flows.
func (b *Bot) buildAttachments(ctx context.Context, m *waE2E.Message) []gateway.Attachment {
	var attachments []gateway.Attachment
	if img := m.GetImageMessage(); img != nil {
		if img.GetFileLength() > imageutil.MaxImageBytes {
			log.Printf("[whatsapp] image declares %d bytes (> %d cap), skipping download", img.GetFileLength(), imageutil.MaxImageBytes)
		} else if data, err := b.downloadCapped(ctx, img, imageutil.MaxImageBytes, "image"); err != nil {
			log.Printf("[whatsapp] image download failed: %v", err)
		} else if out, mime, ok := prepareImage(data, img.GetMimetype()); ok {
			attachments = append(attachments, gateway.Attachment{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(out),
				MIMEType: mime,
			})
		} else {
			log.Printf("[whatsapp] image exceeds size cap, skipping")
		}
	}
	if aud := m.GetAudioMessage(); aud != nil {
		if aud.GetFileLength() > maxAudioBytes {
			log.Printf("[whatsapp] audio declares %d bytes (> %d cap), skipping download", aud.GetFileLength(), maxAudioBytes)
		} else if data, err := b.downloadCapped(ctx, aud, maxAudioBytes, "audio"); err != nil {
			log.Printf("[whatsapp] audio download failed: %v", err)
		} else if out, mime, ok := prepareAudio(data, aud.GetMimetype()); ok {
			attachments = append(attachments, gateway.Attachment{
				Type:     "audio",
				Data:     base64.StdEncoding.EncodeToString(out),
				MIMEType: mime,
			})
		} else {
			log.Printf("[whatsapp] audio exceeds %d byte cap, skipping", maxAudioBytes)
		}
	}
	return attachments
}

// downloadCapped downloads media to a temp file and reads it into memory only
// when the ACTUAL size is within capBytes. whatsmeow's Download buffers the
// whole response body, and the declared FileLength is frequently absent for
// relayed messages, so the cap cannot rely on the declared length alone: the
// file is checked on disk first and a LimitReader guards the read.
func (b *Bot) downloadCapped(ctx context.Context, msg whatsmeow.DownloadableMessage, capBytes uint64, kind string) ([]byte, error) {
	tmp, err := os.CreateTemp("", "famclaw-wa-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp file for %s download: %w", kind, err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := b.client.DownloadToFile(ctx, msg, tmp); err != nil {
		return nil, fmt.Errorf("downloading %s: %w", kind, err)
	}
	st, err := tmp.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s temp file: %w", kind, err)
	}
	if uint64(st.Size()) > capBytes {
		return nil, fmt.Errorf("%s is %d bytes (> %d byte cap)", kind, st.Size(), capBytes)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seeking %s temp file: %w", kind, err)
	}
	data, err := io.ReadAll(io.LimitReader(tmp, int64(capBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s temp file: %w", kind, err)
	}
	if uint64(len(data)) > capBytes {
		return nil, fmt.Errorf("%s exceeds %d byte cap", kind, capBytes)
	}
	return data, nil
}

// setTyping shows or hides the composing indicator. Best-effort: a failed
// presence update is cosmetic and must never fail the message.
func (b *Bot) setTyping(ctx context.Context, jid types.JID, state types.ChatPresence) {
	_ = b.client.SendChatPresence(ctx, jid, state, types.ChatPresenceMediaText)
}

// Send implements gateway.Sender for proactive delivery (reminders,
// approvals). chatID is a bare phone number (resolved to @s.whatsapp.net) or
// a full JID for group chats.
func (b *Bot) Send(ctx context.Context, chatID string, text string) error {
	jid, err := resolveJID(chatID)
	if err != nil {
		return err
	}
	for _, chunk := range gateway.ChunkMessage(gateway.NormalizeReplyForChatGateway(text), chunkBudget) {
		if _, err := b.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(chunk)}); err != nil {
			return fmt.Errorf("sending WhatsApp message to %s: %w", chatID, err)
		}
	}
	return nil
}

// stderrLogger adapts the standard log package (stderr) to whatsmeow's
// waLog.Logger. whatsmeow's own Stdout logger writes to stdout, which this
// repo reserves for MCP JSON-RPC.
type stderrLogger struct {
	mod string
}

func (l stderrLogger) output(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if l.mod != "" {
		log.Printf("[whatsapp:%s] %s", l.mod, msg)
		return
	}
	log.Printf("[whatsapp] %s", msg)
}

func (l stderrLogger) Errorf(format string, args ...any) { l.output(format, args...) }
func (l stderrLogger) Warnf(format string, args ...any)  { l.output(format, args...) }
func (l stderrLogger) Infof(format string, args ...any)  { l.output(format, args...) }
func (l stderrLogger) Debugf(string, ...any)             {}
func (l stderrLogger) Sub(module string) waLog.Logger    { return stderrLogger{mod: module} }
