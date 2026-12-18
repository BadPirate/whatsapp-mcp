package main

// Messages missing from messages.db (lharries/whatsapp-mcp#97): what the bridge
// sends, what the owner sends from the phone, and the history that fills the
// gaps. Every JID and text here is made up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var (
	testOwn        = types.NewJID("31600000009", types.DefaultUserServer)
	testOwnLID     = types.NewJID("100000000000009", types.HiddenUserServer)
	testContactPN  = types.NewJID("31600000001", types.DefaultUserServer)
	testContactLID = types.NewJID("100000000000001", types.HiddenUserServer)
)

// newTestClient is a logged-in, never connected whatsmeow client on a scratch
// session database, which knows the contact's LID for their phone number.
func newTestClient(t *testing.T) *whatsmeow.Client {
	client, _ := newTestClientAt(t)
	return client
}

// newTestClientAt is newTestClient and the path of its session database.
func newTestClientAt(t *testing.T) (*whatsmeow.Client, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "whatsapp.db")
	container, err := sqlstore.New(ctx, "sqlite3", "file:"+path+"?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { container.Close() })
	device := container.NewDevice()
	own := testOwn
	own.Device = 3
	device.ID = &own
	device.LID = testOwnLID
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{0}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	if err := device.LIDs.PutLIDMapping(ctx, testContactLID, testContactPN); err != nil {
		t.Fatal(err)
	}
	return whatsmeow.NewClient(device, waLog.Noop), path
}

// testLIDBook knows the contact's two addresses both ways.
type testLIDBook struct{}

func (testLIDBook) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	if pn.User == testContactPN.User {
		return testContactLID, nil
	}
	return types.EmptyJID, errors.New("none")
}

func (testLIDBook) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if lid.User == testContactLID.User {
		return testContactPN, nil
	}
	return types.EmptyJID, errors.New("none")
}

type row struct {
	chat, sender, content, mediaType string
	fromMe                           bool
	placeholder                      int
	quoted                           sql.NullString
}

func readMessage(t *testing.T, s *MessageStore, id string) (row, bool) {
	t.Helper()
	var r row
	var mediaType sql.NullString
	err := s.db.QueryRow(`SELECT chat_jid, sender, content, media_type, is_from_me, placeholder, quoted_message_id
		FROM messages WHERE id = ?`, id).Scan(&r.chat, &r.sender, &r.content, &mediaType, &r.fromMe, &r.placeholder, &r.quoted)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false
	} else if err != nil {
		t.Fatal(err)
	}
	r.mediaType = mediaType.String
	return r, true
}

func countRows(t *testing.T, s *MessageStore, id string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// (a) A message sent through the bridge is stored, under the chat the
// contact's other messages are in, whichever address it was sent to.
func TestSentMessageIsStored(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	r := fakePNtoLID{testContactPN.User: testContactLID.User}
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if err := s.StoreChat(testContactLID.String(), "Alex", t0); err != nil {
		t.Fatal(err)
	}

	// Sent to the phone number: filed under the LID chat, the name kept.
	chat, err := s.saveSentMessage(ctx, r, testOwn.User, "", testContactPN,
		&waProto.Message{Conversation: proto.String("sent by the bridge")}, "OUT1", t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if chat != testContactLID.String() {
		t.Errorf("filed under %s, want %s", chat, testContactLID)
	}
	got, ok := readMessage(t, s, "OUT1")
	if !ok || got.chat != testContactLID.String() || !got.fromMe || got.sender != testOwn.User || got.content != "sent by the bridge" {
		t.Errorf("OUT1 = %+v (stored %v)", got, ok)
	}
	var name string
	var last time.Time
	s.db.QueryRow(`SELECT name, last_message_time FROM chats WHERE jid = ?`, testContactLID.String()).Scan(&name, &last)
	if name != "Alex" || !last.Equal(t0.Add(time.Minute)) {
		t.Errorf("chat name %q last %v", name, last)
	}

	// Sent to the LID, as a reply: the quoted message is kept.
	reply := &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{
		Text: proto.String("a reply"), ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("IN1")}}}
	if _, err := s.saveSentMessage(ctx, r, testOwn.User, "", testContactLID, reply, "OUT2", t0); err != nil {
		t.Fatal(err)
	}
	if got, _ := readMessage(t, s, "OUT2"); got.chat != testContactLID.String() || !got.quoted.Valid || got.quoted.String != "IN1" {
		t.Errorf("OUT2 = %+v", got)
	}

	// A photo with a caption, to a group (stays the group's JID).
	group := types.NewJID("120363000000000001", types.GroupServer)
	photo := &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("look"), URL: proto.String("https://example.invalid/x")}}
	if _, err := s.saveSentMessage(ctx, r, testOwn.User, "Group", group, photo, "OUT3", t0); err != nil {
		t.Fatal(err)
	}
	if got, _ := readMessage(t, s, "OUT3"); got.chat != group.String() || got.mediaType != "image" || got.content != "look" || !got.fromMe {
		t.Errorf("OUT3 = %+v", got)
	}

	// A reaction, stored as received ones are.
	react := &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Text: proto.String("👍")}}
	if _, err := s.saveSentMessage(ctx, r, testOwn.User, "", testContactLID, react, "OUT4", t0); err != nil {
		t.Fatal(err)
	}
	if got, _ := readMessage(t, s, "OUT4"); got.content != "[reaction: 👍]" || !got.fromMe {
		t.Errorf("OUT4 = %+v", got)
	}

	// The phone's copy of the same message arriving later (history sync) is
	// the same row, not a second one.
	if err := s.StoreMessage("OUT1", testContactLID.String(), testOwn.User, "sent by the bridge", t0.Add(time.Minute), true,
		"", "", "", nil, nil, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, "OUT1"); n != 1 {
		t.Errorf("OUT1 rows = %d", n)
	}

	if _, err := s.saveSentMessage(ctx, r, testOwn.User, "", testContactLID, &waProto.Message{}, "", t0); err == nil {
		t.Error("a sent message without an id was accepted")
	}
}

// storeSentMessage, as sendWhatsAppMessage and sendReaction call it with the
// real client: a new chat gets a name, and the message is in the LID chat.
func TestStoreSentMessageWithClient(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	resp := whatsmeow.SendResponse{ID: "OUT9", Timestamp: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	if note := storeSentMessage(client, s, testContactPN, &waProto.Message{Conversation: proto.String("hi")}, resp); note != "" {
		t.Fatalf("note = %q", note)
	}
	got, ok := readMessage(t, s, "OUT9")
	if !ok || got.chat != testContactLID.String() || !got.fromMe || got.sender != testOwn.User {
		t.Errorf("OUT9 = %+v (stored %v)", got, ok)
	}
	var name string
	s.db.QueryRow(`SELECT name FROM chats WHERE jid = ?`, testContactLID.String()).Scan(&name)
	if name == "" {
		t.Error("a new chat got no name")
	}

	// A store that cannot write says so in the answer instead of hiding it.
	s.db.Close()
	if note := storeSentMessage(client, s, testContactPN, &waProto.Message{Conversation: proto.String("hi")}, resp); note == "" {
		t.Error("a failed write gave no note")
	}
}

// (b) A message the owner types on the phone, as whatsmeow delivers it to this
// device, lands in the contact's LID chat with is_from_me set, whether the
// stanza names the contact by LID, by phone number, or not at all (only the
// DeviceSentMessage's destination does).
func TestPhoneSentMessageIsStored(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	t0 := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)

	cases := []struct {
		id   string
		chat types.JID
		alt  types.JID
		dest string
	}{
		{"PH1", testContactLID, testContactPN, ""},                // recipient LID, peer_recipient_pn
		{"PH2", testContactPN, types.EmptyJID, ""},                // recipient by phone number only
		{"PH3", testOwn, types.EmptyJID, testContactLID.String()}, // no recipient: own chat, destination in the DSM
	}
	for i, c := range cases {
		sender := testOwnLID
		sender.Device = 0
		raw := &waProto.Message{Conversation: proto.String("typed on the phone")}
		if c.dest != "" {
			raw = &waProto.Message{DeviceSentMessage: &waProto.DeviceSentMessage{DestinationJID: proto.String(c.dest), Message: raw}}
		}
		evt := (&events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: c.chat, Sender: sender, IsFromMe: true, RecipientAlt: c.alt},
				ID:            c.id,
				Timestamp:     t0.Add(time.Duration(i) * time.Minute),
			},
			RawMessage: raw,
		}).UnwrapRaw()
		if !handleMessage(client, s, evt, waLog.Noop) {
			t.Fatalf("%s: handler reported a failure", c.id)
		}
		got, ok := readMessage(t, s, c.id)
		if !ok || got.chat != testContactLID.String() || !got.fromMe || got.content != "typed on the phone" {
			t.Errorf("%s = %+v (stored %v)", c.id, got, ok)
		}
	}

	// The contact's reply, by LID with their phone number beside it, is the same chat.
	in := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: testContactLID, Sender: testContactLID, SenderAlt: testContactPN},
			ID:            "IN1", Timestamp: t0.Add(time.Hour),
		},
		RawMessage: &waProto.Message{Conversation: proto.String("a reply")},
	}
	if !handleMessage(client, s, in.UnwrapRaw(), waLog.Noop) {
		t.Fatal("incoming: handler reported a failure")
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, testContactLID.String()).Scan(&n)
	if n != 4 {
		t.Errorf("messages in the LID chat = %d, want 4", n)
	}
}

// A message the database would not take is reported as a failure, so
// whatsmeow leaves it unacknowledged and it is delivered again, instead of
// being acknowledged and lost. Protocol plumbing is still a success.
func TestFailedWriteIsReported(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	plumbing := &events.Message{
		Info:       types.MessageInfo{MessageSource: types.MessageSource{Chat: testContactLID, Sender: testContactLID}, ID: "P1", Timestamp: time.Now()},
		RawMessage: &waProto.Message{SenderKeyDistributionMessage: &waProto.SenderKeyDistributionMessage{}},
	}
	if !handleMessage(client, s, plumbing.UnwrapRaw(), waLog.Noop) {
		t.Error("a message with nothing to store counted as a failure")
	}

	s.db.Close()
	evt := &events.Message{
		Info:       types.MessageInfo{MessageSource: types.MessageSource{Chat: testContactLID, Sender: testOwn, IsFromMe: true}, ID: "X1", Timestamp: time.Now()},
		RawMessage: &waProto.Message{Conversation: proto.String("lost?")},
	}
	if handleMessage(client, s, evt.UnwrapRaw(), waLog.Noop) {
		t.Error("a message that was not stored counted as handled")
	}
	und := &events.UndecryptableMessage{Info: evt.Info}
	if storeUndecryptable(client, s, und, waLog.Noop) {
		t.Error("a placeholder that was not stored counted as handled")
	}
}

// A placeholder never overwrites a message stored for real, whichever path
// stores it later; a real message replaces a placeholder.
func TestPlaceholderNeverReplacesARealMessage(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Now().UTC()
	s.StoreChat("1@lid", "x", t0)
	s.StoreMessage("M", "1@lid", "me", "the real text", t0, true, "", "", "", nil, nil, nil, 0, "")
	if err := s.StorePlaceholder("M", "1@lid", "me", "[message could not be decrypted yet]", t0, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := readMessage(t, s, "M"); got.content != "the real text" || got.placeholder != 0 {
		t.Errorf("M = %+v", got)
	}
	s.StorePlaceholder("P", "1@lid", "me", "[unsupported message]", t0, true)
	s.StorePlaceholder("P", "1@lid", "me", "[unsupported message: x]", t0, true)
	s.StoreMessage("P", "1@lid", "me", "now readable", t0, true, "", "", "", nil, nil, nil, 0, "")
	if got, _ := readMessage(t, s, "P"); got.content != "now readable" || got.placeholder != 0 || countRows(t, s, "P") != 1 {
		t.Errorf("P = %+v", got)
	}
}

func historyMsg(id string, fromMe bool, ts int64, msg *waProto.Message) *waHistorySync.HistorySyncMsg {
	return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
		Key:              &waProto.MessageKey{ID: proto.String(id), FromMe: proto.Bool(fromMe), RemoteJID: proto.String(testContactPN.String())},
		MessageTimestamp: proto.Uint64(uint64(ts)),
		Message:          msg,
	}}
}

// A history sync conversation goes to the chat live messages use: the LID,
// learned from the conversation, the sync's own mappings or the LID store.
func TestHistoryChatJID(t *testing.T) {
	ctx := context.Background()
	pn := testContactPN.String()
	none := fakePNtoLID{}
	mappings := historyPNToLID([]*waHistorySync.PhoneNumberToLIDMapping{
		{PnJID: proto.String(pn), LidJID: proto.String(testContactLID.String())},
		{PnJID: proto.String("bogus@"), LidJID: proto.String("x")},
	})
	for name, c := range map[string]struct {
		conv     *waHistorySync.Conversation
		r        lidResolver
		mappings map[string]types.JID
		want     types.JID
	}{
		"conversation's own LID": {&waHistorySync.Conversation{ID: proto.String(pn), LidJID: proto.String(testContactLID.String())}, none, nil, testContactLID},
		"sync's mappings":        {&waHistorySync.Conversation{ID: proto.String(pn)}, none, mappings, testContactLID},
		"LID store":              {&waHistorySync.Conversation{ID: proto.String(pn)}, fakePNtoLID{testContactPN.User: testContactLID.User}, nil, testContactLID},
		"unknown":                {&waHistorySync.Conversation{ID: proto.String(pn)}, none, nil, testContactPN},
		"LID conversation":       {&waHistorySync.Conversation{ID: proto.String(testContactLID.String())}, none, nil, testContactLID},
		"group":                  {&waHistorySync.Conversation{ID: proto.String("120363000000000001@g.us")}, none, mappings, types.NewJID("120363000000000001", types.GroupServer)},
	} {
		got, err := historyChatJID(ctx, c.r, c.conv, c.mappings)
		if err != nil || got != c.want {
			t.Errorf("%s: got %v %v, want %v", name, got, err, c.want)
		}
	}
}

// History sync (the phone's pushes and on-demand answers) stores the owner's
// own messages with the other side's, fills a gap without duplicating what
// is there, replaces a placeholder, and reports the oldest message.
func TestHistoryFillsTheOwnersMessages(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC).Unix()
	lid := testContactLID.String()
	s.StoreChat(lid, "Alex", time.Unix(base, 0))
	// What live events stored: the contact's messages and a placeholder.
	s.StoreMessage("H2", lid, testContactLID.User, "their question", time.Unix(base+60, 0), false, "", "", "", nil, nil, nil, 0, "")
	s.StorePlaceholder("H3", lid, testOwn.User, "[message could not be decrypted yet]", time.Unix(base+120, 0), true)

	conv := &waHistorySync.Conversation{
		ID: proto.String(testContactPN.String()),
		Messages: []*waHistorySync.HistorySyncMsg{
			historyMsg("H4", true, base+180, &waProto.Message{Conversation: proto.String("my second answer")}),
			historyMsg("H3", true, base+120, &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("my answer")}}),
			historyMsg("H2", false, base+60, &waProto.Message{Conversation: proto.String("their question")}),
			historyMsg("H1", true, base, &waProto.Message{DeviceSentMessage: &waProto.DeviceSentMessage{
				DestinationJID: proto.String(lid), Message: &waProto.Message{Conversation: proto.String("my opener")}}}),
			historyMsg("H0", false, base-60, &waProto.Message{SenderKeyDistributionMessage: &waProto.SenderKeyDistributionMessage{}}),
		},
	}
	stored, oldest := s.storeHistoryConversation(testContactLID, "", testOwn.User, conv, waLog.Noop)
	if stored != 4 {
		t.Errorf("stored = %d, want 4", stored)
	}
	for id, want := range map[string]string{"H1": "my opener", "H2": "their question", "H3": "my answer", "H4": "my second answer"} {
		got, ok := readMessage(t, s, id)
		fromMe := id != "H2"
		if !ok || got.chat != lid || got.content != want || got.fromMe != fromMe || got.placeholder != 0 || countRows(t, s, id) != 1 {
			t.Errorf("%s = %+v (stored %v)", id, got, ok)
		}
		if fromMe && got.sender != testOwn.User {
			t.Errorf("%s sender = %q", id, got.sender)
		}
	}
	if oldest == nil || oldest.ID != "H0" || oldest.Chat != testContactPN || oldest.FromMe || oldest.Time.Unix() != base-60 {
		t.Errorf("oldest = %+v", oldest)
	}
	var name string
	s.db.QueryRow(`SELECT name FROM chats WHERE jid = ?`, lid).Scan(&name)
	if name != "Alex" {
		t.Errorf("chat name = %q", name)
	}
}

// The backfill asks page after page, each anchored on the oldest message of
// the answer before, and stops when the pages are done or the phone has no
// more.
func TestBackfillPages(t *testing.T) {
	var sent []historyAnchor
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var logs []string
	b := &backfiller{
		send: func(a historyAnchor, count int) (string, error) {
			if count != backfillPageSize {
				t.Errorf("count = %d", count)
			}
			sent = append(sent, a)
			return "REQ-" + a.ID + "-" + a.Chat.Server, nil
		},
		now:       func() time.Time { return now },
		logf:      func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) },
		afterFunc: func(time.Duration, func()) {},
	}
	chat := testContactLID.String()
	first := []historyAnchor{{Chat: testContactLID, ID: "A0", Time: now}}
	if err := b.start(chat, first, 3); err != nil {
		t.Fatal(err)
	}
	if err := b.start(chat, first, 3); !errors.Is(err, errBackfillRunning) {
		t.Errorf("second start: %v", err)
	}
	if b.status(chat) == "" || !b.waitingFor("REQ-A0-lid") {
		t.Error("not waiting while running")
	}

	b.answered("other@lid", "", 50, 50, &historyAnchor{ID: "Z"})   // not ours: nothing asked
	b.answered(chat, "REQ-OTHER", 50, 50, &historyAnchor{ID: "Z"}) // another request's answer
	b.answered(chat, "REQ-A0-lid", 50, 40, &historyAnchor{Chat: testContactLID, ID: "A1"})
	b.answered(chat, "REQ-A1-lid", 50, 50, &historyAnchor{Chat: testContactLID, ID: "A2"})
	b.answered(chat, "REQ-A2-lid", 50, 50, &historyAnchor{Chat: testContactLID, ID: "A3"}) // third page: done
	if len(sent) != 3 || sent[0].ID != "A0" || sent[1].ID != "A1" || sent[2].ID != "A2" {
		t.Errorf("sent = %+v", sent)
	}
	if b.status(chat) != "" {
		t.Error("still running after the last page")
	}

	// The phone has nothing older: stop early.
	sent = nil
	b.start(chat, first, 5)
	b.answered(chat, "REQ-A0-lid", 0, 0, nil)
	if len(sent) != 1 || b.status(chat) != "" {
		t.Errorf("empty answer: sent %d, status %q", len(sent), b.status(chat))
	}
	// An answer that does not reach further back stops it too.
	sent = nil
	b.start(chat, first, 5)
	b.answered(chat, "REQ-A0-lid", 1, 1, &historyAnchor{ID: "A0"})
	if len(sent) != 1 || b.status(chat) != "" {
		t.Errorf("same anchor: sent %d", len(sent))
	}

	// An answer that names the request but carries nothing for the chat
	// ends it; one naming another request does not.
	sent = nil
	b.start(chat, first, 5)
	b.sessionAnswered("REQ-OTHER")
	if b.status(chat) == "" {
		t.Error("ended by another request's answer")
	}
	b.sessionAnswered("REQ-A0-lid")
	if len(sent) != 1 || b.status(chat) != "" {
		t.Errorf("answer without the chat: sent %d, status %q", len(sent), b.status(chat))
	}
	// After a page moved on, the first request's id no longer ends it.
	b.start(chat, first, 5)
	b.answered(chat, "REQ-A0-lid", 50, 50, &historyAnchor{Chat: testContactLID, ID: "A1"})
	b.sessionAnswered("REQ-A0-lid")
	if b.status(chat) == "" {
		t.Error("ended by the previous page's answer")
	}
	b.sessionAnswered("REQ-A1-lid")

	// A phone that never answers does not block the chat for good.
	b.start(chat, first, 2)
	now = now.Add(backfillAnswerWait + time.Second)
	if err := b.start(chat, first, 2); err != nil {
		t.Errorf("start after an unanswered request: %v", err)
	}
	// Without a client nothing is asked.
	if err := (&backfiller{}).start(chat, first, 1); err == nil {
		t.Error("started without a way to send")
	}
	// Every request going out is logged with its anchor.
	if len(logs) == 0 || !strings.Contains(logs[0], "sent history request REQ-A0-lid") || !strings.Contains(logs[0], "chat as LID") {
		t.Errorf("logs = %q", logs)
	}
}

// The first page is asked for under both of a direct chat's addresses, as
// the phone answers only the one it files the chat under. The address that
// answers carries the next pages; the other's late answer is not counted,
// and the backfill waits until both have answered with nothing.
func TestBackfillAsksUnderBothAddresses(t *testing.T) {
	var sent []historyAnchor
	b := &backfiller{
		send: func(a historyAnchor, _ int) (string, error) {
			sent = append(sent, a)
			return fmt.Sprintf("REQ%d", len(sent)), nil
		},
		logf:      func(string, ...any) {},
		afterFunc: func(time.Duration, func()) {},
	}
	chat := testContactLID.String()
	both := []historyAnchor{{Chat: testContactPN, ID: "A0"}, {Chat: testContactLID, ID: "A0"}}

	if err := b.start(chat, both, 3); err != nil || len(sent) != 2 {
		t.Fatalf("start: %v, sent %d", err, len(sent))
	}
	// The phone answers under the LID; the next page goes there only.
	b.answered(chat, "REQ2", 50, 50, &historyAnchor{Chat: testContactLID, ID: "A1"})
	if len(sent) != 3 || sent[2].Chat != testContactLID || sent[2].ID != "A1" {
		t.Fatalf("next page = %+v", sent)
	}
	// The phone-number request's answer, late, changes nothing.
	b.answered(chat, "REQ1", 50, 50, &historyAnchor{Chat: testContactPN, ID: "X"})
	b.sessionAnswered("REQ1")
	if len(sent) != 3 || b.status(chat) == "" {
		t.Errorf("late answer: sent %d, status %q", len(sent), b.status(chat))
	}
	b.sessionAnswered("REQ3")

	// Nothing under either address: done only once both answered.
	sent = nil
	b.start(chat, both, 3)
	b.answered(chat, "REQ1", 0, 0, nil)
	if b.status(chat) == "" {
		t.Error("ended while the other address may still answer")
	}
	b.sessionAnswered("REQ2")
	if b.status(chat) != "" {
		t.Error("still waiting after both answered")
	}

	// One address failing to send still asks under the other.
	sent = nil
	failing := &backfiller{
		send: func(a historyAnchor, _ int) (string, error) {
			if a.Chat == testContactPN {
				return "", errors.New("offline")
			}
			return "REQ", nil
		},
		logf:      func(string, ...any) {},
		afterFunc: func(time.Duration, func()) {},
	}
	if err := failing.start(chat, both, 1); err != nil || !failing.waitingFor("REQ") {
		t.Errorf("one address failing: %v", err)
	}
}

// A request the phone never answers is logged.
func TestUnansweredRequestIsLogged(t *testing.T) {
	var fire []func()
	var logs []string
	b := &backfiller{
		send:      func(historyAnchor, int) (string, error) { return "REQ", nil },
		logf:      func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) },
		afterFunc: func(_ time.Duration, f func()) { fire = append(fire, f) },
	}
	b.start("1@lid", []historyAnchor{{Chat: testContactLID, ID: "A0"}}, 1)
	for _, f := range fire {
		f()
	}
	if !strings.Contains(strings.Join(logs, "\n"), "no answer from the phone to history request REQ") {
		t.Errorf("logs = %q", logs)
	}
}

// POST /api/backfill finds the chat by either address and anchors on its
// newest stored message (or the one named). The request names the chat by
// phone number, as the phone files its history.
func TestStartBackfill(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	lid := testContactLID.String()
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.StoreChat(lid, "Alex", t0)
	s.StoreMessage("OLD", lid, testContactLID.User, "older", t0, false, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("NEW", lid, testOwn.User, "newer", t0.Add(time.Hour), true, "", "", "", nil, nil, nil, 0, "")

	var sent []historyAnchor
	send := func(a historyAnchor, _ int) (string, error) { sent = append(sent, a); return "REQ", nil }
	d := backfillDeps{lids: testLIDBook{}, b: &backfiller{send: send, logf: func(string, ...any) {}}}

	resp, status := startBackfill(ctx, s, d, BackfillRequest{ChatJID: testContactPN.String()})
	if status != http.StatusOK || !resp.Success || resp.ChatJID != lid || resp.AnchorMessageID != "NEW" || resp.AskedByID != 0 {
		t.Fatalf("by phone number: %d %+v", status, resp)
	}
	// Asked under both addresses, the phone number first.
	if len(sent) != 2 || sent[0].Chat != testContactPN || sent[1].Chat != testContactLID {
		t.Fatalf("anchors = %+v", sent)
	}
	for _, a := range sent {
		if a.ID != "NEW" || !a.FromMe || !a.Time.Equal(t0.Add(time.Hour)) {
			t.Errorf("anchor = %+v", a)
		}
	}
	if resp, status := startBackfill(ctx, s, d, BackfillRequest{ChatJID: lid}); status != http.StatusConflict || resp.Success {
		t.Errorf("while running: %d %+v", status, resp)
	}

	// Without the phone number the LID chat is asked for as it is.
	d2 := backfillDeps{lids: fakePNtoLID{}, b: &backfiller{send: send, logf: func(string, ...any) {}}}
	resp, status = startBackfill(ctx, s, d2, BackfillRequest{ChatJID: lid, BeforeMessageID: "OLD", Pages: 2})
	if status != http.StatusOK || resp.AnchorMessageID != "OLD" || sent[len(sent)-1].Chat != testContactLID {
		t.Errorf("named anchor: %d %+v %+v", status, resp, sent[len(sent)-1])
	}

	for name, req := range map[string]BackfillRequest{
		"no chat":      {},
		"bad pages":    {ChatJID: "2@lid", Pages: backfillMaxPages + 1},
		"no messages":  {ChatJID: "2@lid"},
		"unknown id":   {ChatJID: "3@lid", BeforeMessageID: "NOPE"},
		"too many ids": {ChatJID: lid, MessageIDs: make([]string, fetchByIDMax+1)},
	} {
		dd := backfillDeps{lids: testLIDBook{}, b: &backfiller{send: send}}
		if resp, status := startBackfill(ctx, s, dd, req); resp.Success || status == http.StatusOK {
			t.Errorf("%s: %d %+v", name, status, resp)
		}
	}
}

// A message newer than the newest stored one (the gap a history page cannot
// reach) is asked for by id: the ids whatsmeow kept a message secret for, the
// ids stored replies quote, and the ids the caller names; never one stored.
func TestBackfillAsksForNewerMessagesByID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	lid := testContactLID.String()
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.StoreChat(lid, "Alex", t0)
	s.StoreMessage("STORED", lid, testContactLID.User, "hi", t0, false, "", "", "", nil, nil, nil, 0, "")
	// The owner's phone reply came in undecryptable: only a placeholder.
	s.StoreMessage("PLACEHELD", lid, testOwn.User, "", t0, true, "", "", "", nil, nil, nil, 0, "")
	s.db.Exec(`UPDATE messages SET placeholder = 1 WHERE id = 'PLACEHELD'`)
	// A stored reply quoting a message that is not stored.
	s.StoreMessage("REPLY", lid, testContactLID.User, "re", t0, false, "", "", "", nil, nil, nil, 0, "QUOTED")

	// whatsmeow's session store kept a secret for the owner's later reply from
	// the phone (under the LID chat) and a contact's message (under the phone
	// number), and for the stored message.
	client, path := newTestClientAt(t)
	for _, m := range []struct {
		chat, sender types.JID
		id           string
	}{
		{testContactLID, testOwnLID, "STORED"},
		{testContactPN, testContactPN, "THEIRS"},
		{testContactLID, testOwnLID, "PHONE-REPLY"},
		{testContactLID, testOwnLID, "PLACEHELD"},
		{types.NewJID("100000000000002", types.HiddenUserServer), testOwnLID, "OTHER-CHAT"},
	} {
		if err := client.Store.MsgSecrets.PutMessageSecret(ctx, m.chat, m.sender, m.id, make([]byte, 32)); err != nil {
			t.Fatal(err)
		}
	}
	sessionDB, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer sessionDB.Close()

	var asked []messageRef
	d := backfillDeps{
		lids:    testLIDBook{},
		b:       &backfiller{send: func(historyAnchor, int) (string, error) { return "REQ", nil }, logf: func(string, ...any) {}},
		secrets: func(chats []string) ([]secretRef, error) { return sessionSecretRefs(sessionDB, chats) },
		resend:  func(refs []messageRef) error { asked = append(asked, refs...); return nil },
	}
	resp, status := startBackfill(ctx, s, d, BackfillRequest{ChatJID: lid, MessageIDs: []string{"BRIDGE-SEND", "STORED"}})
	if status != http.StatusOK || !resp.Success || resp.AskedByID != 5 {
		t.Fatalf("%d %+v", status, resp)
	}
	keys := map[string]bool{}
	for _, r := range asked {
		k := client.BuildMessageKey(r.Chat, r.Sender, r.ID)
		keys[fmt.Sprintf("%s %s %t", k.GetID(), k.GetRemoteJID(), k.GetFromMe())] = true
	}
	for _, want := range []string{
		// Named by the caller: both addresses, both directions.
		"BRIDGE-SEND " + lid + " true", "BRIDGE-SEND " + lid + " false",
		"BRIDGE-SEND " + testContactPN.String() + " true", "BRIDGE-SEND " + testContactPN.String() + " false",
		// From the session store, as whatsmeow recorded them.
		"PHONE-REPLY " + lid + " true",
		"PLACEHELD " + lid + " true",
		"THEIRS " + testContactPN.String() + " false",
		// Quoted by a stored reply.
		"QUOTED " + lid + " true", "QUOTED " + lid + " false",
	} {
		if !keys[want] {
			t.Errorf("not asked: %s (asked %v)", want, keys)
		}
	}
	for k := range keys {
		if strings.HasPrefix(k, "STORED ") || strings.HasPrefix(k, "OTHER-CHAT ") || strings.HasPrefix(k, "REPLY ") {
			t.Errorf("asked for %s", k)
		}
	}

	// With nothing stored to count back from, asking by id still works.
	asked = nil
	resp, status = startBackfill(ctx, s, d, BackfillRequest{ChatJID: "100000000000005@lid", MessageIDs: []string{"LONE"}})
	if status != http.StatusOK || !resp.Success || resp.AnchorMessageID != "" || len(asked) != 2 {
		t.Errorf("no anchor: %d %+v %+v", status, resp, asked)
	}
	// A failed resend with no history to ask for is not a success.
	d.resend = func([]messageRef) error { return errors.New("offline") }
	if resp, status := startBackfill(ctx, s, d, BackfillRequest{ChatJID: "100000000000005@lid", MessageIDs: []string{"LONE"}}); resp.Success || status == http.StatusOK {
		t.Errorf("failed resend: %d %+v", status, resp)
	}
}

// The by-id request is the placeholder resend request whatsmeow sends for a
// message it could not decrypt, keyed as the phone stores the message.
func TestPlaceholderResendRequest(t *testing.T) {
	client := newTestClient(t)
	group := types.NewJID("120000000000000001", types.GroupServer)
	msg := placeholderResendRequest(client, []messageRef{
		{Chat: testContactLID, ID: "MINE"},
		{Chat: testContactLID, Sender: testContactLID, ID: "THEIRS"},
		{Chat: group, Sender: testContactLID, ID: "IN-GROUP"},
	})
	op := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	if op.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND {
		t.Fatalf("type = %v", op.GetPeerDataOperationRequestType())
	}
	reqs := op.GetPlaceholderMessageResendRequest()
	if len(reqs) != 3 {
		t.Fatalf("%d keys", len(reqs))
	}
	if k := reqs[0].GetMessageKey(); k.GetID() != "MINE" || !k.GetFromMe() || k.GetRemoteJID() != testContactLID.String() {
		t.Errorf("own key = %+v", k)
	}
	if k := reqs[1].GetMessageKey(); k.GetID() != "THEIRS" || k.GetFromMe() || k.GetParticipant() != "" {
		t.Errorf("contact key = %+v", k)
	}
	if k := reqs[2].GetMessageKey(); k.GetFromMe() || k.GetParticipant() != testContactLID.String() || k.GetRemoteJID() != group.String() {
		t.Errorf("group key = %+v", k)
	}
	if err := resendRequester(client, nil)([]messageRef{{Chat: testContactLID, ID: "X"}}); err == nil {
		t.Error("sent while not connected")
	}
}

// A copy the phone sends back for a by-id request is stored as the message.
func TestResentCopyIsStored(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: testContactLID, Sender: testOwnLID, IsFromMe: true},
			ID:            "PHONE-REPLY",
			Timestamp:     time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		},
		Message:              &waProto.Message{Conversation: proto.String("later reply")},
		UnavailableRequestID: "REQ",
	}
	if !handleMessage(client, s, evt, waLog.Noop) {
		t.Fatal("not stored")
	}
	if r, ok := readMessage(t, s, "PHONE-REPLY"); !ok || r.content != "later reply" || !r.fromMe || r.chat != testContactLID.String() {
		t.Errorf("stored %+v %t", r, ok)
	}
}

// The request sent to the phone carries the anchor as WhatsApp expects it.
func TestHistoryRequestCarriesTheAnchor(t *testing.T) {
	client := newTestClient(t)
	a := historyAnchor{Chat: testContactLID, ID: "A1", FromMe: true, Time: time.Unix(1764576000, 0)}
	msg := historyRequest(client, a, 50)
	req := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if req.GetChatJID() != testContactLID.String() || req.GetOldestMsgID() != "A1" || !req.GetOldestMsgFromMe() ||
		req.GetOnDemandMsgCount() != 50 || req.GetOldestMsgTimestampMS() != 1764576000 {
		t.Errorf("request = %+v", req)
	}
	if _, err := historyRequestSender(client)(a, 50); err == nil {
		t.Error("sent while not connected")
	}
}

// captureLog keeps what a waLog.Logger was asked to log.
type captureLog struct{ lines *[]string }

func (c captureLog) Warnf(f string, a ...any)  { *c.lines = append(*c.lines, fmt.Sprintf(f, a...)) }
func (c captureLog) Errorf(f string, a ...any) { *c.lines = append(*c.lines, fmt.Sprintf(f, a...)) }
func (c captureLog) Infof(f string, a ...any)  { *c.lines = append(*c.lines, fmt.Sprintf(f, a...)) }
func (c captureLog) Debugf(string, ...any)     {}
func (c captureLog) Sub(string) waLog.Logger   { return c }

// The phone's on-demand answer reaches the backfill by its request id, and
// every history sync is logged by kind and size, never by a chat's address.
func TestOnDemandAnswerReachesTheBackfill(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	var lines []string
	logger := captureLog{&lines}

	saved := backfills
	t.Cleanup(func() { backfills = saved })
	var sent []historyAnchor
	backfills = &backfiller{
		send: func(a historyAnchor, _ int) (string, error) {
			sent = append(sent, a)
			return fmt.Sprintf("REQ%d", len(sent)), nil
		},
		logf:      logger.Infof,
		afterFunc: func(time.Duration, func()) {},
	}
	lid := testContactLID.String()
	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC).Unix()
	both := []historyAnchor{{Chat: testContactPN, ID: "A0"}, {Chat: testContactLID, ID: "A0"}}
	if err := backfills.start(lid, both, 2); err != nil {
		t.Fatal(err)
	}

	onDemand := waHistorySync.HistorySync_ON_DEMAND
	handleHistorySync(client, s, &events.HistorySync{
		Data: &waHistorySync.HistorySync{SyncType: &onDemand, Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(testContactPN.String()),
			Messages: []*waHistorySync.HistorySyncMsg{
				historyMsg("B1", true, base, &waProto.Message{Conversation: proto.String("older")}),
			},
		}}},
		Notification: &waE2E.HistorySyncNotification{PeerDataRequestSessionID: proto.String("REQ1")},
	}, logger)

	if _, ok := readMessage(t, s, "B1"); !ok {
		t.Error("answer not stored")
	}
	// The next page goes to the address that answered.
	if len(sent) != 3 || sent[2].ID != "B1" || sent[2].Chat != testContactPN {
		t.Errorf("sent = %+v", sent)
	}
	all := strings.Join(lines, "\n")
	if !strings.Contains(all, "History sync received: type ON_DEMAND, chunk 0, progress 0%, 1 conversations, request \"REQ1\" (a backfill waits on it: true)") {
		t.Errorf("logs = %s", all)
	}
	if strings.Contains(all, "older") {
		t.Errorf("message text logged: %s", all)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "History sync received") && (strings.Contains(l, testContactPN.User) || strings.Contains(l, testContactLID.User)) {
			t.Errorf("address logged: %s", l)
		}
	}
}

// What the phone sends about history is logged by kind, count and request id.
func TestPeerProtocolMessageIsLogged(t *testing.T) {
	var lines []string
	logger := captureLog{&lines}
	own := types.MessageInfo{MessageSource: types.MessageSource{Chat: testOwn, Sender: testOwn, IsFromMe: true}}
	onDemand := waE2E.HistorySyncType_ON_DEMAND
	logPeerProtocolMessage(&events.Message{Info: own, Message: &waProto.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		HistorySyncNotification: &waE2E.HistorySyncNotification{SyncType: &onDemand, PeerDataRequestSessionID: proto.String("REQ1")},
	}}}, logger)
	resend := waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND
	logPeerProtocolMessage(&events.Message{Info: own, Message: &waProto.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		PeerDataOperationRequestResponseMessage: &waE2E.PeerDataOperationRequestResponseMessage{
			PeerDataOperationRequestType: &resend, StanzaID: proto.String("REQ2"),
			PeerDataOperationResult: []*waE2E.PeerDataOperationRequestResponseMessage_PeerDataOperationResult{{}, {}},
		},
	}}}, logger)
	logPeerProtocolMessage(&events.Message{Info: own, Message: &waProto.Message{Conversation: proto.String("hi")}}, logger)
	if len(lines) != 2 || !strings.Contains(lines[0], "type ON_DEMAND") || !strings.Contains(lines[0], `request "REQ1"`) ||
		!strings.Contains(lines[1], "peer request REQ2 (PLACEHOLDER_MESSAGE_RESEND) with 2 results") {
		t.Errorf("lines = %q", lines)
	}
}

// A peer message from the phone that could not be decrypted is logged, not
// filed as a chat message.
func TestUndecryptablePeerMessageIsLogged(t *testing.T) {
	s := newTestStore(t)
	client := newTestClient(t)
	var lines []string
	evt := &events.UndecryptableMessage{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: testOwn, Sender: testOwn, IsFromMe: true},
		ID:            "PEER1", Category: "peer", Timestamp: time.Now(),
	}}
	if !storeUndecryptable(client, s, evt, captureLog{&lines}) {
		t.Fatal("not handled")
	}
	if _, ok := readMessage(t, s, "PEER1"); ok {
		t.Error("stored as a chat message")
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "PEER1") {
		t.Errorf("lines = %q", lines)
	}
}
