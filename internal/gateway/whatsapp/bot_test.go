package whatsapp

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/imageutil"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// fakeSession is an in-memory waSession for tests.
type fakeSession struct {
	loggedIn    bool
	sentJIDs    []types.JID
	sentTexts   []string
	sendErr     error
	imgData     []byte
	audData     []byte
	dlErr       error
	presences   []types.ChatPresence
	added       int
	removedIDs  []uint32
	downloads   int
	disconnects int

	mu sync.Mutex // guards the mutating fake state below (concurrent turns)
}

func (f *fakeSession) IsLoggedIn() bool { return f.loggedIn }
func (f *fakeSession) Connect() error   { return nil }
func (f *fakeSession) Disconnect()      { f.mu.Lock(); defer f.mu.Unlock(); f.disconnects++ }
func (f *fakeSession) AddEventHandler(whatsmeow.EventHandler) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added++
	return uint32(f.added)
}
func (f *fakeSession) RemoveEventHandler(id uint32) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedIDs = append(f.removedIDs, id)
	return true
}
func (f *fakeSession) GetQRChannel(context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	ch := make(chan whatsmeow.QRChannelItem)
	close(ch)
	return ch, nil
}
func (f *fakeSession) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	if f.sendErr != nil {
		return whatsmeow.SendResponse{}, f.sendErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentJIDs = append(f.sentJIDs, to)
	f.sentTexts = append(f.sentTexts, msg.GetConversation())
	return whatsmeow.SendResponse{}, nil
}
func (f *fakeSession) DownloadToFile(_ context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloads++
	if f.dlErr != nil {
		return f.dlErr
	}
	var data []byte
	switch msg.(type) {
	case *waE2E.ImageMessage:
		data = f.imgData
	case *waE2E.AudioMessage:
		data = f.audData
	default:
		return fmt.Errorf("unexpected downloadable message %T", msg)
	}
	_, err := file.Write(data)
	return err
}
func (f *fakeSession) SendChatPresence(_ context.Context, _ types.JID, state types.ChatPresence, _ types.ChatPresenceMedia) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.presences = append(f.presences, state)
	return nil
}

func newTestBot(f *fakeSession) *Bot {
	return &Bot{client: f, turnSem: make(chan struct{}, maxConcurrentTurns)}
}

// handleAndWait dispatches one event and blocks until any per-message
// handler goroutine started by handleEvent has finished, so tests can
// assert on handler-visible state deterministically.
func handleAndWait(b *Bot, e any, handleMsg func(context.Context, gateway.Message) gateway.Reply) {
	b.handleEvent(context.Background(), e, handleMsg)
	b.inFlight.Wait()
}

func senderJID() types.JID { return testJID("15551234567", "s.whatsapp.net") }

// messageInfo builds a MessageInfo without promoted-field literals (the
// module's go directive predates go1.27, which relaxes that restriction).
func messageInfo(chat, sender types.JID, pushName string) types.MessageInfo {
	info := types.MessageInfo{PushName: pushName}
	info.Chat = chat
	info.Sender = sender
	return info
}

func textEvent(text string) *events.Message {
	return &events.Message{
		Info:    messageInfo(senderJID(), senderJID(), "Mom"),
		Message: &waE2E.Message{Conversation: proto.String(text)},
	}
}

func TestSend(t *testing.T) {
	cases := []struct {
		name       string
		chatID     string
		text       string
		sendErr    error
		wantErrSub string
		wantJID    types.JID
		wantChunks int
		wantTexts  []string
	}{
		{
			name:   "bare number resolves to user JID",
			chatID: "15551234567", text: "hello",
			wantJID: senderJID(), wantChunks: 1, wantTexts: []string{"hello"},
		},
		{
			name:   "group JID preserved",
			chatID: "120363312345678901@g.us", text: "hi all",
			wantJID: testJID("120363312345678901", "g.us"), wantChunks: 1, wantTexts: []string{"hi all"},
		},
		{
			name:   "over-budget text chunks",
			chatID: "15551234567", text: strings.Repeat("x", chunkBudget+100),
			wantJID: senderJID(), wantChunks: 2,
		},
		{
			name:   "empty chat ID rejected",
			chatID: "", text: "hello", wantErrSub: "empty WhatsApp chat ID",
		},
		{
			name:   "send failure wrapped",
			chatID: "15551234567", text: "hello", sendErr: errors.New("boom"),
			wantErrSub: "sending WhatsApp message to 15551234567",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSession{sendErr: tc.sendErr}
			b := newTestBot(f)
			err := b.Send(context.Background(), tc.chatID, tc.text)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("Send error = %v, want containing %q", err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(f.sentTexts) != tc.wantChunks {
				t.Fatalf("sent %d chunks, want %d", len(f.sentTexts), tc.wantChunks)
			}
			for i, jid := range f.sentJIDs {
				if jid != tc.wantJID {
					t.Errorf("chunk %d sent to %v, want %v", i, jid, tc.wantJID)
				}
			}
			if tc.wantTexts != nil {
				for i, want := range tc.wantTexts {
					if f.sentTexts[i] != want {
						t.Errorf("chunk %d = %q, want %q", i, f.sentTexts[i], want)
					}
				}
			}
		})
	}
}

func TestHandleMessageText(t *testing.T) {
	f := &fakeSession{}
	b := newTestBot(f)
	var got gateway.Message
	handleAndWait(b, textEvent("hello"), func(_ context.Context, msg gateway.Message) gateway.Reply {
		got = msg
		return gateway.Reply{}
	})
	if got.Gateway != "whatsapp" || got.ExternalID != "15551234567@s.whatsapp.net" || got.Text != "hello" || got.DisplayName != "Mom" {
		t.Fatalf("unexpected message: %+v", got)
	}
	if len(got.Attachments) != 0 {
		t.Errorf("text message should carry no attachments, got %d", len(got.Attachments))
	}
}

func TestHandleMessageDelivery(t *testing.T) {
	cases := []struct {
		name          string
		event         *events.Message
		wantHandled   bool
		wantGroup     bool
		wantGroupID   string
		wantTexts     []string
		wantPresences []types.ChatPresence
	}{
		{
			name: "DM reply delivered to chat",
			event: func() *events.Message {
				e := textEvent("hello")
				e.Message = &waE2E.Message{Conversation: proto.String("hello")}
				return e
			}(),
			wantHandled: true, wantTexts: []string{"hi there"},
			wantPresences: []types.ChatPresence{types.ChatPresenceComposing, types.ChatPresencePaused},
		},
		{
			name: "own echo skipped",
			event: func() *events.Message {
				e := textEvent("hello")
				e.Info.IsFromMe = true
				return e
			}(),
		},
		{
			name: "status broadcast skipped",
			event: func() *events.Message {
				e := textEvent("hello")
				e.Info.Chat = testJID("status", "broadcast")
				e.Info.Sender = testJID("status", "broadcast")
				return e
			}(),
		},
		{
			name: "content-free message skipped",
			event: func() *events.Message {
				e := textEvent("")
				e.Message = &waE2E.Message{}
				return e
			}(),
		},
		{
			name: "view-once skipped",
			event: func() *events.Message {
				e := textEvent("")
				e.Message = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}
				e.IsViewOnce = true
				return e
			}(),
		},
		{
			name: "group message carries group ID and replies to group",
			event: func() *events.Message {
				e := textEvent("group hello")
				e.Info.Chat = testJID("120363312345678901", "g.us")
				e.Info.IsGroup = true
				return e
			}(),
			wantHandled: true, wantGroup: true, wantGroupID: "120363312345678901@g.us",
			wantTexts:     []string{"hi there"},
			wantPresences: []types.ChatPresence{types.ChatPresenceComposing, types.ChatPresencePaused},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSession{imgData: testPNG(t, 64, 64)}
			b := newTestBot(f)
			var got gateway.Message
			handled := false
			handleAndWait(b, tc.event, func(_ context.Context, msg gateway.Message) gateway.Reply {
				handled = true
				got = msg
				return gateway.Reply{Text: "hi there"}
			})
			if handled != tc.wantHandled {
				t.Fatalf("handled = %v, want %v", handled, tc.wantHandled)
			}
			if !tc.wantHandled {
				if len(f.sentTexts) != 0 {
					t.Errorf("skipped event still sent %d messages", len(f.sentTexts))
				}
				if f.downloads != 0 {
					t.Errorf("skipped event triggered %d media downloads, want 0", f.downloads)
				}
				return
			}
			if got.IsGroup != tc.wantGroup || got.GroupID != tc.wantGroupID {
				t.Errorf("group = %v/%q, want %v/%q", got.IsGroup, got.GroupID, tc.wantGroup, tc.wantGroupID)
			}
			if strings.Join(f.sentTexts, "|") != strings.Join(tc.wantTexts, "|") {
				t.Errorf("sent texts = %v, want %v", f.sentTexts, tc.wantTexts)
			}
			if len(f.presences) != len(tc.wantPresences) {
				t.Errorf("presences = %v, want %v", f.presences, tc.wantPresences)
			}
			for i := range tc.wantPresences {
				if f.presences[i] != tc.wantPresences[i] {
					t.Errorf("presence %d = %q, want %q", i, f.presences[i], tc.wantPresences[i])
				}
			}
		})
	}
}

func TestStartRegistersHandlerOnce(t *testing.T) {
	f := &fakeSession{}
	b := newTestBot(f)
	handle := func(context.Context, gateway.Message) gateway.Reply { return gateway.Reply{} }

	// First Start: not logged in, QR channel closes immediately → pairing
	// fails, the connection is torn down, and the router's backoff loop
	// retries Start on the same Bot.
	if err := b.Start(context.Background(), handle); err == nil {
		t.Fatal("first Start returned nil, want pairing error")
	}
	if f.disconnects != 1 {
		t.Errorf("disconnects after failed pairing = %d, want 1 (leaked connection per retry)", f.disconnects)
	}
	// Second Start (retry): already logged in; a pre-cancelled ctx makes it
	// reach the shutdown path immediately. The pairing-failure retry must not
	// stack a second event handler.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.loggedIn = true
	if err := b.Start(ctx, handle); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if f.added != 1 {
		t.Errorf("event handler added %d times across Start retries, want 1", f.added)
	}
	if f.disconnects != 2 {
		t.Errorf("disconnects after shutdown = %d, want 2", f.disconnects)
	}
	if len(f.removedIDs) != 1 || f.removedIDs[0] != 1 {
		t.Fatalf("removed handler IDs = %v, want [1]", f.removedIDs)
	}
	// Third Start: a clean shutdown clears the registration, so re-entry must
	// register again — a stale once-only guard would leave the client
	// connected with no handler and silently drop every inbound message.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := b.Start(ctx2, handle); err != nil {
		t.Fatalf("third Start: %v", err)
	}
	if f.added != 2 {
		t.Errorf("event handler added %d times total, want 2 (re-entry must re-register)", f.added)
	}
	wantRemoved := []uint32{1, 2}
	if len(f.removedIDs) != len(wantRemoved) {
		t.Fatalf("removed handler IDs = %v, want %v", f.removedIDs, wantRemoved)
	}
	for i, id := range wantRemoved {
		if f.removedIDs[i] != id {
			t.Errorf("removed handler IDs = %v, want %v", f.removedIDs, wantRemoved)
			break
		}
	}
	if f.disconnects != 3 {
		t.Errorf("disconnects after third shutdown = %d, want 3", f.disconnects)
	}
}

func TestHandleEventDoesNotBlockDispatcher(t *testing.T) {
	f := &fakeSession{imgData: testPNG(t, 64, 64)}
	b := newTestBot(f)
	// whatsmeow invokes event handlers synchronously under a lock, so a slow
	// router round trip handled inline would stall every later event on the
	// connection. handleEvent must return promptly regardless.
	release := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		b.handleEvent(context.Background(), textEvent("hi"), func(context.Context, gateway.Message) gateway.Reply {
			<-release
			return gateway.Reply{Text: "done"}
		})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("handleEvent blocked on a slow router turn; dispatcher would stall")
	}
	close(release)
	b.inFlight.Wait()
	if len(f.sentTexts) != 1 || f.sentTexts[0] != "done" {
		t.Errorf("sent texts = %v, want [done] after the slow turn completes", f.sentTexts)
	}
}

func TestSkippedMessageDoesNotDownloadMedia(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*events.Message)
	}{
		{
			name: "own media echo",
			mutate: func(e *events.Message) {
				e.Info.IsFromMe = true
			},
		},
		{
			name: "status broadcast media",
			mutate: func(e *events.Message) {
				e.Info.Chat = testJID("status", "broadcast")
				e.Info.Sender = testJID("status", "broadcast")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSession{imgData: testPNG(t, 64, 64)}
			b := newTestBot(f)
			e := &events.Message{
				Info:    messageInfo(senderJID(), senderJID(), "Mom"),
				Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}},
			}
			tc.mutate(e)
			handled := false
			handleAndWait(b, e, func(context.Context, gateway.Message) gateway.Reply {
				handled = true
				return gateway.Reply{}
			})
			if handled {
				t.Error("message that must be skipped was handled")
			}
			if f.downloads != 0 {
				t.Errorf("downloads = %d, want 0 (skip must precede download)", f.downloads)
			}
		})
	}
}

func TestHandleMessageImageAttachment(t *testing.T) {
	e := &events.Message{
		Info: messageInfo(senderJID(), senderJID(), "Mom"),
		Message: &waE2E.Message{
			Conversation: proto.String("look at this"),
			ImageMessage: &waE2E.ImageMessage{},
		},
	}
	f := &fakeSession{imgData: testPNG(t, 64, 64)}
	b := newTestBot(f)
	var got gateway.Message
	handleAndWait(b, e, func(_ context.Context, msg gateway.Message) gateway.Reply {
		got = msg
		return gateway.Reply{}
	})
	if len(got.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1", len(got.Attachments))
	}
	att := got.Attachments[0]
	if att.Type != "image" || att.MIMEType != "image/jpeg" {
		t.Fatalf("attachment = %s/%s, want image/image/jpeg", att.Type, att.MIMEType)
	}
	raw, err := base64.StdEncoding.DecodeString(att.Data)
	if err != nil {
		t.Fatalf("attachment data is not valid base64: %v", err)
	}
	if raw[0] != 0xFF || raw[1] != 0xD8 {
		t.Error("decoded attachment is not JPEG data")
	}
	if len(f.sentTexts) != 0 {
		t.Errorf("empty reply should not send, got %v", f.sentTexts)
	}
}

func TestHandleMessageAudioAttachment(t *testing.T) {
	e := &events.Message{
		Info:    messageInfo(senderJID(), senderJID(), ""),
		Message: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}},
	}
	f := &fakeSession{audData: []byte("ogg-bytes-here")}
	b := newTestBot(f)
	var got gateway.Message
	handleAndWait(b, e, func(_ context.Context, msg gateway.Message) gateway.Reply {
		got = msg
		return gateway.Reply{}
	})
	if len(got.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1", len(got.Attachments))
	}
	att := got.Attachments[0]
	if att.Type != "audio" || att.MIMEType != "audio/ogg" {
		t.Fatalf("attachment = %s/%s, want audio/audio/ogg", att.Type, att.MIMEType)
	}
	raw, err := base64.StdEncoding.DecodeString(att.Data)
	if err != nil || string(raw) != "ogg-bytes-here" {
		t.Fatalf("audio round-trip failed: %q, %v", raw, err)
	}
}

func TestHandleMessageMediaFailuresDontDropText(t *testing.T) {
	cases := []struct {
		name         string
		dlErr        error
		oversizedImg bool
		wantHandled  bool
		wantAttTypes []string
	}{
		{name: "download error keeps text", dlErr: errors.New("network"), wantHandled: true},
		{name: "oversized image dropped, text kept", oversizedImg: true, wantHandled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := testPNG(t, 64, 64)
			if tc.oversizedImg {
				img = make([]byte, 5*1024*1024+1)
			}
			f := &fakeSession{dlErr: tc.dlErr, imgData: img}
			b := newTestBot(f)
			e := &events.Message{
				Info:    messageInfo(senderJID(), senderJID(), ""),
				Message: &waE2E.Message{Conversation: proto.String("caption"), ImageMessage: &waE2E.ImageMessage{}},
			}
			var got gateway.Message
			handled := false
			handleAndWait(b, e, func(_ context.Context, msg gateway.Message) gateway.Reply {
				handled = true
				got = msg
				return gateway.Reply{}
			})
			if handled != tc.wantHandled {
				t.Fatalf("handled = %v, want %v", handled, tc.wantHandled)
			}
			if len(got.Attachments) != 0 {
				t.Errorf("expected no attachments, got %d", len(got.Attachments))
			}
			if got.Text != "caption" {
				t.Errorf("text = %q, want caption preserved", got.Text)
			}
		})
	}
}

// TestSessionDSNPragmasApplied pins that the mattn-style shorthand DSN keys
// used by sessionDSN (_journal/_timeout/_fk) are actually understood by the
// pure-Go modernc.org/sqlite driver, so the session store really runs in WAL
// mode with a busy timeout and foreign keys enforced.
func TestSessionDSNPragmasApplied(t *testing.T) {
	cases := []struct {
		name   string
		pragma string
		want   string
	}{
		{name: "WAL journal mode", pragma: "journal_mode", want: "wal"},
		{name: "busy timeout", pragma: "busy_timeout", want: "5000"},
		{name: "foreign keys on", pragma: "foreign_keys", want: "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", sessionDSN(filepath.Join(t.TempDir(), "store.db")))
			if err != nil {
				t.Fatalf("opening store: %v", err)
			}
			defer db.Close()
			var got string
			if err := db.QueryRow("PRAGMA " + tc.pragma).Scan(&got); err != nil {
				t.Fatalf("querying %s: %v", tc.pragma, err)
			}
			if got != tc.want {
				t.Errorf("PRAGMA %s = %q, want %q", tc.pragma, got, tc.want)
			}
		})
	}
}

// TestCloseIsNilSafe proves Close does not panic when no session-store
// container is attached (test-injected fake sessions).
func TestCloseIsNilSafe(t *testing.T) {
	b := newTestBot(&fakeSession{})
	b.Close()
	b.Close()
}

// TestDeclaredFileLengthSkipsDownload proves oversized media is rejected from
// its declared length BEFORE any download allocation happens.
func TestDeclaredFileLengthSkipsDownload(t *testing.T) {
	f := &fakeSession{imgData: testPNG(t, 64, 64), audData: []byte("opus")}
	b := newTestBot(f)
	e := &events.Message{
		Info: messageInfo(senderJID(), senderJID(), ""),
		Message: &waE2E.Message{
			Conversation: proto.String("caption"),
			ImageMessage: &waE2E.ImageMessage{FileLength: proto.Uint64(imageutil.MaxImageBytes + 1)},
			AudioMessage: &waE2E.AudioMessage{FileLength: proto.Uint64(maxAudioBytes + 1)},
		},
	}
	var got gateway.Message
	handleAndWait(b, e, func(_ context.Context, msg gateway.Message) gateway.Reply {
		got = msg
		return gateway.Reply{}
	})
	if f.downloads != 0 {
		t.Errorf("downloads = %d, want 0 (declared length exceeds cap)", f.downloads)
	}
	if got.Text != "caption" {
		t.Errorf("text = %q, want caption preserved", got.Text)
	}
	if len(got.Attachments) != 0 {
		t.Errorf("expected no attachments, got %d", len(got.Attachments))
	}
}

// TestShutdownDrainsInFlight proves Start waits for an in-progress message
// handler before Disconnect, so a reply is not cut off mid-flight.
func TestShutdownDrainsInFlight(t *testing.T) {
	f := &fakeSession{loggedIn: true}
	b := newTestBot(f)
	release := make(chan struct{})
	started := make(chan struct{})
	handle := func(context.Context, gateway.Message) gateway.Reply {
		close(started)
		<-release
		return gateway.Reply{Text: "done"}
	}
	// Simulate an inbound message whose handler goroutine blocks mid-turn.
	go b.handleEvent(context.Background(), textEvent("hi"), handle)
	<-started
	// Start runs until ctx cancellation; cancel while the handler is in flight.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.Start(ctx, handle)
	}()
	time.Sleep(50 * time.Millisecond) // let Start reach <-ctx.Done()
	cancel()
	select {
	case <-done:
		t.Fatal("Start returned while a message handler was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start never drained in-flight handlers")
	}
	if f.disconnects != 1 {
		t.Errorf("disconnects = %d, want 1 after drain", f.disconnects)
	}
}

// TestPerMessageDeadline proves each handler goroutine runs under a bounded
// context (a wedged download or router turn cannot park forever), and that
// cancelling the server-lifetime ctx does NOT abort an in-flight turn — the
// handler keeps its own deadline so drainInFlight can deliver the reply.
func TestPerMessageDeadline(t *testing.T) {
	f := &fakeSession{loggedIn: true}
	b := newTestBot(f)
	release := make(chan struct{})
	started := make(chan struct{})
	var handlerCtx context.Context
	handle := func(ctx context.Context, msg gateway.Message) gateway.Reply {
		handlerCtx = ctx
		close(started)
		<-release
		return gateway.Reply{Text: "done"}
	}
	serverCtx, cancelServer := context.WithCancel(context.Background())
	defer cancelServer()
	go b.handleEvent(serverCtx, textEvent("hi"), handle)
	<-started
	// Shutdown signal fires while the handler is mid-turn.
	cancelServer()
	close(release)
	b.inFlight.Wait()
	if _, ok := handlerCtx.Deadline(); !ok {
		t.Error("handler ctx has no deadline; a wedged turn would run forever")
	}
	if len(f.sentTexts) != 1 || f.sentTexts[0] != "done" {
		t.Errorf("sentTexts = %v, want the reply delivered despite server-ctx cancellation", f.sentTexts)
	}
}

// TestUndeclaredOversizeDroppedAfterDownload proves media WITHOUT a declared
// FileLength is still capped: the actual downloaded size is enforced before
// the blob reaches the attachment path.
func TestUndeclaredOversizeDroppedAfterDownload(t *testing.T) {
	f := &fakeSession{imgData: make([]byte, imageutil.MaxImageBytes+1), audData: make([]byte, maxAudioBytes+1)}
	b := newTestBot(f)
	e := &events.Message{
		Info: messageInfo(senderJID(), senderJID(), ""),
		Message: &waE2E.Message{
			Conversation: proto.String("look"),
			ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/png")},
			AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String("audio/ogg")},
		},
	}
	var got gateway.Message
	handleAndWait(b, e, func(_ context.Context, msg gateway.Message) gateway.Reply {
		got = msg
		return gateway.Reply{}
	})
	if f.downloads != 2 {
		t.Errorf("downloads = %d, want 2 (download happens, cap enforced on actual size)", f.downloads)
	}
	if len(got.Attachments) != 0 {
		t.Errorf("attachments = %d, want 0 (actual size exceeds cap)", len(got.Attachments))
	}
	if got.Text != "look" {
		t.Errorf("text = %q, want caption preserved", got.Text)
	}
}

// TestDispatchDuringDrainIsGated proves a message arriving while the shutdown
// drain has latched closing is dropped instead of Add-ing on the WaitGroup
// concurrently with Wait (runtime misuse that panics the process).
func TestDispatchDuringDrainIsGated(t *testing.T) {
	f := &fakeSession{loggedIn: true}
	b := newTestBot(f)
	b.closeMu.Lock()
	b.closing = true
	b.closeMu.Unlock()
	called := false
	b.handleEvent(context.Background(), textEvent("hi"), func(context.Context, gateway.Message) gateway.Reply {
		called = true
		return gateway.Reply{Text: "x"}
	})
	if called {
		t.Error("message dispatched during drain window; want gated drop")
	}
	b.inFlight.Wait() // must not panic
	// A fresh Start re-arms dispatch.
	b.closeMu.Lock()
	b.closing = false
	b.closeMu.Unlock()
	b.handleEvent(context.Background(), textEvent("hi"), func(context.Context, gateway.Message) gateway.Reply {
		called = true
		return gateway.Reply{}
	})
	b.inFlight.Wait()
	if !called {
		t.Error("message not dispatched after closing re-armed")
	}
}

// TestConcurrentTurnsCapped proves bursts of inbound messages cannot stack
// unbounded media-buffering goroutines: at most maxConcurrentTurns turns run
// at once, and the overflow waits for a slot.
func TestConcurrentTurnsCapped(t *testing.T) {
	f := &fakeSession{loggedIn: true}
	b := newTestBot(f)
	release := make(chan struct{})
	var mu sync.Mutex
	running, peak := 0, 0
	handle := func(context.Context, gateway.Message) gateway.Reply {
		mu.Lock()
		running++
		if running > peak {
			peak = running
		}
		mu.Unlock()
		<-release
		mu.Lock()
		running--
		mu.Unlock()
		return gateway.Reply{}
	}
	for i := range maxConcurrentTurns + 3 {
		b.handleEvent(context.Background(), textEvent(fmt.Sprintf("m%d", i)), handle)
	}
	// Wait for the semaphore to saturate.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := running
		mu.Unlock()
		if n == maxConcurrentTurns || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	n := running
	mu.Unlock()
	if n != maxConcurrentTurns {
		t.Fatalf("running turns = %d, want %d (cap saturated, overflow queued)", n, maxConcurrentTurns)
	}
	close(release)
	b.inFlight.Wait()
	mu.Lock()
	p := peak
	mu.Unlock()
	if p != maxConcurrentTurns {
		t.Errorf("peak concurrent turns = %d, want %d", p, maxConcurrentTurns)
	}
}
