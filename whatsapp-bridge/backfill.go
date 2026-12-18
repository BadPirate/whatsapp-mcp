package main

// Filling gaps in a chat's stored history from the owner's phone.
//
// Messages can be missing from messages.db for good: the owner's own messages
// from before this bridge stored them (lharries/whatsapp-mcp#97), anything
// sent or received while the bridge was not running long enough for WhatsApp
// to stop queueing for it, and whatever the first sync after pairing left out.
// No live event will bring those back. The phone keeps the whole history,
// though, and answers an on-demand history sync request (whatsmeow's
// BuildHistorySyncRequest, sent to the phone as a peer message) with up to 50
// messages before a message it knows. The answer arrives as an ordinary
// *events.HistorySync of type ON_DEMAND and is stored by handleHistorySync,
// both sides of the chat, which fills the gaps among them.
//
// A backfill asks for a number of pages, newest first: the first anchored on
// the newest message stored for the chat (or one the caller names), each next
// one on the oldest message of the previous answer. Asking is only done on
// request (POST /api/backfill, the MCP tool request_chat_history), never on a
// timer.
//
// The request only counts BACK from a message the phone knows (its fields are
// the "oldest" message's id, direction and time; mautrix-whatsapp uses it for
// backwards backfill only, and the one public attempt with a made-up id and
// the current time got no answer, whatsmeow#654). It cannot reach messages
// newer than the newest one stored. Those come back two other ways:
//
//   - by id: the phone answers a placeholder resend request (the one whatsmeow
//     sends for a message it could not decrypt) with its full copy of any
//     message it holds. The ids come from whatsmeow's own session store, which
//     records the id of every decrypted message that carries a message secret
//     (what phones send nowadays) whether or not messages.db kept it; from
//     replies in the chat that quote a message not stored; and from the caller
//     (the message_id send_message answered). See missingMessageRefs.
//   - by a newer anchor: once any later message of the chat is stored (the
//     next one sent or received), the ordinary backfill counts back across
//     the gap from it.
//
// For a LID chat the request names the phone-number chat, as mautrix-whatsapp
// does: the phone files its history by phone number.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

const (
	// backfillPageSize is how many messages one request asks for (whatsmeow
	// recommends 50).
	backfillPageSize = 50
	// backfillDefaultPages and backfillMaxPages bound one backfill.
	backfillDefaultPages = 4
	backfillMaxPages     = 20
	// backfillAnswerWait is how long a page may go unanswered before the
	// backfill counts as ended (a phone that is offline answers nothing).
	backfillAnswerWait = 3 * time.Minute
	// backfillSendTimeout bounds sending one request to the phone.
	backfillSendTimeout = 30 * time.Second
	// fetchByIDMax bounds the messages one call asks for by id, and
	// fetchByIDBatch how many keys go in one request to the phone.
	fetchByIDMax   = 50
	fetchByIDBatch = 10
)

// historyAnchor is a message a history request counts back from.
type historyAnchor struct {
	Chat   types.JID
	ID     string
	FromMe bool
	Time   time.Time
}

// historyPNToLID reads the phone-number/LID pairs a history sync carries,
// keyed by phone number user part.
func historyPNToLID(mappings []*waHistorySync.PhoneNumberToLIDMapping) map[string]types.JID {
	out := make(map[string]types.JID, len(mappings))
	for _, m := range mappings {
		pn, err := types.ParseJID(m.GetPnJID())
		if err != nil || pn.User == "" {
			continue
		}
		lid, err := types.ParseJID(m.GetLidJID())
		if err != nil || lid.User == "" || lid.Server != types.HiddenUserServer {
			continue
		}
		out[pn.User] = lid.ToNonAD()
	}
	return out
}

// historyChatJID is the chat a history sync conversation is stored under: the
// same one live messages use. A conversation named by phone number goes to the
// contact's LID chat when the conversation itself, the sync's own mappings or
// whatsmeow's LID store know the LID. Without this a conversation synced
// before whatsmeow had stored the sync's mappings (it does so in the
// background) was filed under the phone number.
func historyChatJID(ctx context.Context, r lidResolver, conv *waHistorySync.Conversation, pnToLID map[string]types.JID) (types.JID, error) {
	jid, err := types.ParseJID(conv.GetID())
	if err != nil {
		return types.EmptyJID, err
	}
	alt := types.EmptyJID
	if l, err := types.ParseJID(conv.GetLidJID()); conv.GetLidJID() != "" && err == nil {
		alt = l
	} else if l, ok := pnToLID[jid.User]; ok && jid.Server == types.DefaultUserServer {
		alt = l
	}
	return canonicalChatJID(ctx, r, jid, alt), nil
}

// historyAnchorFor finds the message a backfill of a chat counts back from:
// the one named by beforeID, or else the newest stored message. chatJIDs are
// the addresses the chat may be stored under.
func (store *MessageStore) historyAnchorFor(chatJIDs []string, beforeID string) (*historyAnchor, error) {
	if len(chatJIDs) == 0 {
		return nil, errors.New("no chat")
	}
	q := `SELECT id, chat_jid, is_from_me, timestamp FROM messages WHERE chat_jid IN (?` +
		strings.Repeat(", ?", len(chatJIDs)-1) + `)`
	args := make([]any, 0, len(chatJIDs)+1)
	for _, j := range chatJIDs {
		args = append(args, j)
	}
	if beforeID != "" {
		q += ` AND id = ?`
		args = append(args, beforeID)
	}
	q += ` ORDER BY timestamp DESC LIMIT 1`
	var id, chat string
	var fromMe bool
	var ts time.Time
	if err := store.db.QueryRow(q, args...).Scan(&id, &chat, &fromMe, &ts); err != nil {
		return nil, err
	}
	jid, err := types.ParseJID(chat)
	if err != nil {
		return nil, err
	}
	return &historyAnchor{Chat: jid, ID: id, FromMe: fromMe, Time: ts}, nil
}

// backfillJob is one running backfill of a chat.
type backfillJob struct {
	pagesLeft int    // requests still to send after the one waiting
	anchorID  string // the message the waiting request counts back from
	requestID string // the waiting request's id, which its answer names
	asked     time.Time
	pages     int // answers received
	received  int // messages the answers carried
	stored    int // of those, stored
}

// backfiller keeps the running backfills, one per chat, in memory.
type backfiller struct {
	mu   sync.Mutex
	jobs map[string]*backfillJob
	// send asks the phone for count messages before anchor and returns the
	// request's id.
	send func(anchor historyAnchor, count int) (string, error)
	now  func() time.Time
	logf func(format string, args ...any)
}

// backfills is the bridge's backfiller; main sets its send function once the
// client exists.
var backfills = &backfiller{}

func (b *backfiller) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *backfiller) log(format string, args ...any) {
	if b.logf != nil {
		b.logf(format, args...)
	} else {
		fmt.Printf(format+"\n", args...)
	}
}

// errBackfillRunning is returned while a chat's backfill waits for an answer.
var errBackfillRunning = errors.New("a backfill of this chat is already waiting for the phone")

// start asks the phone for the first page of a chat's history before anchor.
// chat is the JID the chat is stored under, which the answers are matched by.
func (b *backfiller) start(chat string, anchor historyAnchor, pages int) error {
	if pages < 1 {
		pages = 1
	}
	if pages > backfillMaxPages {
		pages = backfillMaxPages
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.send == nil {
		return errors.New("not connected to WhatsApp")
	}
	if b.jobs == nil {
		b.jobs = map[string]*backfillJob{}
	}
	if job, ok := b.jobs[chat]; ok && b.clock().Sub(job.asked) < backfillAnswerWait {
		return errBackfillRunning
	}
	id, err := b.send(anchor, backfillPageSize)
	if err != nil {
		return err
	}
	b.jobs[chat] = &backfillJob{pagesLeft: pages - 1, anchorID: anchor.ID, requestID: id, asked: b.clock()}
	return nil
}

// answered takes an on-demand history answer for chat (the JID it was stored
// under): received messages, stored of them, and the oldest it carried. While
// pages are left and the answer reached further back, the next page is asked
// for, anchored on that oldest message.
func (b *backfiller) answered(chat string, received, stored int, oldest *historyAnchor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	job, ok := b.jobs[chat]
	if !ok {
		return
	}
	job.pages++
	job.received += received
	job.stored += stored
	if job.pagesLeft <= 0 || received == 0 || oldest == nil || oldest.ID == job.anchorID {
		delete(b.jobs, chat)
		b.log("Backfill of %s done: %d pages, %d messages received, %d stored", chat, job.pages, job.received, job.stored)
		return
	}
	id, err := b.send(*oldest, backfillPageSize)
	if err != nil {
		delete(b.jobs, chat)
		b.log("Backfill of %s stopped after %d pages: %v", chat, job.pages, err)
		return
	}
	job.pagesLeft--
	job.anchorID = oldest.ID
	job.requestID = id
	job.asked = b.clock()
}

// sessionAnswered ends the backfill still waiting on request sessionID once
// the phone's answer to it is in: an answer that carried nothing for the chat
// (the phone has no more, or does not know the anchor) names the request but
// no conversation, and would otherwise leave the backfill waiting.
func (b *backfiller) sessionAnswered(sessionID string) {
	if sessionID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for chat, job := range b.jobs {
		if job.requestID == sessionID {
			delete(b.jobs, chat)
			b.log("Backfill of %s done: the phone had nothing before message %s (%d pages, %d messages stored)",
				chat, job.anchorID, job.pages, job.stored)
		}
	}
}

// status describes a chat's running backfill, or "" when there is none.
func (b *backfiller) status(chat string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	job, ok := b.jobs[chat]
	if !ok || b.clock().Sub(job.asked) >= backfillAnswerWait {
		return ""
	}
	return fmt.Sprintf("%d pages answered so far (%d messages stored), %d more to ask for",
		job.pages, job.stored, job.pagesLeft)
}

// pnResolver is the part of whatsmeow's LID store that maps a LID back.
type pnResolver interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
}

// otherAddress is the contact's other address for a direct chat: the phone
// number for a LID, the LID for a phone number; empty when unknown or for
// a group.
func otherAddress(ctx context.Context, r lidResolver, chat types.JID) types.JID {
	switch chat.Server {
	case types.HiddenUserServer:
		if p, ok := r.(pnResolver); ok && p != nil {
			if pn, err := p.GetPNForLID(ctx, chat); err == nil && pn.User != "" {
				return pn.ToNonAD()
			}
		}
	case types.DefaultUserServer:
		if lid := canonicalChatJID(ctx, r, chat, types.EmptyJID); lid != chat {
			return lid
		}
	}
	return types.EmptyJID
}

// historyRequestChat is the chat a history request names: the phone-number
// chat for a LID chat when the number is known, as the phone files history.
func historyRequestChat(ctx context.Context, r lidResolver, chat types.JID) types.JID {
	if chat.Server == types.HiddenUserServer {
		if pn := otherAddress(ctx, r, chat); !pn.IsEmpty() {
			return pn
		}
	}
	return chat
}

// historyRequest is the on-demand history request for count messages before a.
func historyRequest(client *whatsmeow.Client, a historyAnchor, count int) *waE2E.Message {
	return client.BuildHistorySyncRequest(&types.MessageInfo{
		MessageSource: types.MessageSource{Chat: a.Chat, IsFromMe: a.FromMe},
		ID:            a.ID,
		Timestamp:     a.Time,
	}, count)
}

// historyRequestSender sends on-demand history requests to the owner's phone.
func historyRequestSender(client *whatsmeow.Client) func(historyAnchor, int) (string, error) {
	return func(a historyAnchor, count int) (string, error) {
		if !client.IsConnected() {
			return "", errors.New("not connected to WhatsApp")
		}
		ctx, cancel := context.WithTimeout(context.Background(), backfillSendTimeout)
		defer cancel()
		resp, err := client.SendPeerMessage(ctx, historyRequest(client, a, count))
		if err != nil {
			return "", fmt.Errorf("asking the phone for history: %w", err)
		}
		return resp.ID, nil
	}
}

// messageRef names a message the phone is asked for by id: its chat, its
// sender (empty for the owner's own) and id, the key the phone looks it up by.
type messageRef struct {
	Chat   types.JID
	Sender types.JID
	ID     string
}

// secretRef is a row of whatsmeow's message secret table.
type secretRef struct {
	Chat, Sender, ID string
}

// sessionSecretRefs lists, newest first, the messages whatsmeow recorded a
// message secret for in the given chats. whatsmeow writes the row while it
// decrypts the message, before the bridge sees it, so a message the bridge
// did not store still has its id here.
func sessionSecretRefs(db *sql.DB, chats []string) ([]secretRef, error) {
	if db == nil || len(chats) == 0 {
		return nil, nil
	}
	args := make([]any, len(chats))
	for i, c := range chats {
		args[i] = c
	}
	rows, err := db.Query(`SELECT chat_jid, sender_jid, message_id FROM whatsmeow_message_secrets
		WHERE chat_jid IN (?`+strings.Repeat(", ?", len(chats)-1)+`) ORDER BY rowid DESC LIMIT 2000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []secretRef
	for rows.Next() {
		var r secretRef
		if err := rows.Scan(&r.Chat, &r.Sender, &r.ID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (store *MessageStore) hasMessage(id string) bool {
	var one int
	return store.db.QueryRow(`SELECT 1 FROM messages WHERE id = ? LIMIT 1`, id).Scan(&one) == nil
}

// missingMessageRefs lists the messages of a chat to ask the phone for by id,
// at most fetchByIDMax, none of them in messages.db:
//
//   - the ids the caller names (a message_id send_message answered); their
//     direction is not known, so each is asked as the owner's and as the
//     contact's (direct chats), under both of the chat's addresses;
//   - the messages whatsmeow recorded a secret for (secrets), newest first;
//   - messages the chat's stored replies quote.
//
// chats are the chat's addresses, the stored one first.
func (store *MessageStore) missingMessageRefs(chats []types.JID, ids []string, secrets []secretRef) ([]messageRef, error) {
	var out []messageRef
	seen := map[string]bool{}
	take := func(id string) bool {
		if id == "" || seen[id] || len(seen) >= fetchByIDMax || store.hasMessage(id) {
			return false
		}
		seen[id] = true
		return true
	}
	// Asked both ways: as the owner's message and, in a direct chat, the contact's.
	bothWays := func(id string) {
		for _, c := range chats {
			out = append(out, messageRef{Chat: c, ID: id})
			if c.Server == types.DefaultUserServer || c.Server == types.HiddenUserServer {
				out = append(out, messageRef{Chat: c, Sender: c, ID: id})
			}
		}
	}
	for _, id := range ids {
		if take(strings.TrimSpace(id)) {
			bothWays(strings.TrimSpace(id))
		}
	}
	for _, r := range secrets {
		chat, err1 := types.ParseJID(r.Chat)
		sender, err2 := types.ParseJID(r.Sender)
		if err1 != nil || err2 != nil || !take(r.ID) {
			continue
		}
		out = append(out, messageRef{Chat: chat, Sender: sender, ID: r.ID})
	}
	if len(chats) > 0 {
		args := make([]any, len(chats))
		for i, c := range chats {
			args[i] = c.String()
		}
		rows, err := store.db.Query(`SELECT DISTINCT quoted_message_id FROM messages
			WHERE chat_jid IN (?`+strings.Repeat(", ?", len(chats)-1)+`) AND quoted_message_id IS NOT NULL AND quoted_message_id != ''
			ORDER BY timestamp DESC`, args...)
		if err != nil {
			return out, err
		}
		var quoted []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return out, err
			}
			quoted = append(quoted, id)
		}
		rows.Close()
		for _, id := range quoted {
			if take(id) {
				bothWays(id)
			}
		}
	}
	return out, nil
}

// placeholderResendRequest asks the phone for its copies of the given
// messages. Its answer arrives as ordinary message events (UnavailableRequestID
// set), which handleMessage stores at the messages' own times.
func placeholderResendRequest(client *whatsmeow.Client, refs []messageRef) *waE2E.Message {
	reqs := make([]*waE2E.PeerDataOperationRequestMessage_PlaceholderMessageResendRequest, 0, len(refs))
	for _, r := range refs {
		reqs = append(reqs, &waE2E.PeerDataOperationRequestMessage_PlaceholderMessageResendRequest{
			MessageKey: client.BuildMessageKey(r.Chat, r.Sender, r.ID),
		})
	}
	return &waProto.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType:    waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
				PlaceholderMessageResendRequest: reqs,
			},
		},
	}
}

// resendRequester sends placeholder resend requests, fetchByIDBatch keys each.
func resendRequester(client *whatsmeow.Client) func([]messageRef) error {
	return func(refs []messageRef) error {
		if !client.IsConnected() {
			return errors.New("not connected to WhatsApp")
		}
		for i := 0; i < len(refs); i += fetchByIDBatch {
			batch := refs[i:min(i+fetchByIDBatch, len(refs))]
			ctx, cancel := context.WithTimeout(context.Background(), backfillSendTimeout)
			_, err := client.SendPeerMessage(ctx, placeholderResendRequest(client, batch))
			cancel()
			if err != nil {
				return fmt.Errorf("asking the phone for messages by id: %w", err)
			}
		}
		return nil
	}
}

// BackfillRequest is the body of POST /api/backfill.
type BackfillRequest struct {
	ChatJID string `json:"chat_jid"`
	// Pages of 50 messages to ask for, newest first (default 4, at most 20).
	Pages int `json:"pages,omitempty"`
	// BeforeMessageID anchors the first page on this stored message instead
	// of the chat's newest.
	BeforeMessageID string `json:"before_message_id,omitempty"`
	// MessageIDs are messages of the chat to ask for by id, such as the
	// message_id send_message answered (at most 50).
	MessageIDs []string `json:"message_ids,omitempty"`
}

// BackfillResponse is the answer of POST /api/backfill.
type BackfillResponse struct {
	Success         bool   `json:"success"`
	Message         string `json:"message"`
	ChatJID         string `json:"chat_jid,omitempty"`
	AnchorMessageID string `json:"anchor_message_id,omitempty"`
	AnchorTime      string `json:"anchor_time,omitempty"`
	// AskedByID is how many messages not in the store were asked for by id.
	AskedByID int `json:"asked_by_id"`
}

// backfillDeps is what startBackfill reaches outside messages.db.
type backfillDeps struct {
	lids    lidResolver
	b       *backfiller
	secrets func(chats []string) ([]secretRef, error) // whatsmeow's message secrets
	resend  func([]messageRef) error                  // asks the phone by id
}

// startBackfill resolves the chat, asks the phone for the messages it knows
// are missing by id, and for pages of history before the anchor.
func startBackfill(ctx context.Context, store *MessageStore, d backfillDeps, req BackfillRequest) (BackfillResponse, int) {
	given, err := types.ParseJID(strings.TrimSpace(req.ChatJID))
	if err != nil || given.User == "" {
		return BackfillResponse{Message: "chat_jid must be a chat JID, such as 123@lid, 31612345678@s.whatsapp.net or 123-456@g.us"}, http.StatusBadRequest
	}
	given = given.ToNonAD()
	chat := canonicalChatJID(ctx, d.lids, given, types.EmptyJID)
	chats := []types.JID{chat}
	if other := otherAddress(ctx, d.lids, chat); !other.IsEmpty() {
		chats = append(chats, other)
	} else if given != chat {
		chats = append(chats, given)
	}
	jids := make([]string, len(chats))
	for i, c := range chats {
		jids[i] = c.String()
	}
	pages := req.Pages
	if pages == 0 {
		pages = backfillDefaultPages
	}
	if pages < 1 || pages > backfillMaxPages {
		return BackfillResponse{Message: fmt.Sprintf("pages must be between 1 and %d", backfillMaxPages)}, http.StatusBadRequest
	}
	if len(req.MessageIDs) > fetchByIDMax {
		return BackfillResponse{Message: fmt.Sprintf("at most %d message_ids", fetchByIDMax)}, http.StatusBadRequest
	}
	resp := BackfillResponse{ChatJID: chat.String()}

	// By id: what the phone holds and messages.db does not, newer than the
	// newest stored message included.
	var secrets []secretRef
	if d.secrets != nil {
		if secrets, err = d.secrets(jids); err != nil {
			d.b.log("Reading message ids from the session store failed: %v", err)
		}
	}
	refs, err := store.missingMessageRefs(chats, req.MessageIDs, secrets)
	if err != nil {
		return BackfillResponse{Message: fmt.Sprintf("Error finding the chat's missing messages: %v", err)}, http.StatusInternalServerError
	}
	var notes []string
	if len(refs) > 0 && d.resend != nil {
		ids := map[string]bool{}
		for _, r := range refs {
			ids[r.ID] = true
		}
		if err := d.resend(refs); err != nil {
			notes = append(notes, fmt.Sprintf("Could not ask the phone for %d missing messages by id: %v.", len(ids), err))
		} else {
			resp.AskedByID = len(ids)
			notes = append(notes, fmt.Sprintf("Asked the phone for %d messages by id that are not stored.", len(ids)))
		}
	}

	// Pages before the anchor.
	anchor, err := store.historyAnchorFor(jids, strings.TrimSpace(req.BeforeMessageID))
	switch {
	case errors.Is(err, sql.ErrNoRows) && req.BeforeMessageID != "":
		return BackfillResponse{Message: "before_message_id is not a stored message of this chat", ChatJID: chat.String()}, http.StatusNotFound
	case errors.Is(err, sql.ErrNoRows):
		notes = append(notes, "No message of this chat is stored yet to count back from.")
	case err != nil:
		return BackfillResponse{Message: fmt.Sprintf("Error finding the chat's messages: %v", err)}, http.StatusInternalServerError
	default:
		resp.AnchorMessageID = anchor.ID
		resp.AnchorTime = anchor.Time.UTC().Format(time.RFC3339)
		anchor.Chat = historyRequestChat(ctx, d.lids, anchor.Chat)
		if s := d.b.status(chat.String()); s != "" {
			notes = append(notes, "A backfill of this chat is already running: "+s+".")
		} else if err := d.b.start(chat.String(), *anchor, pages); err != nil {
			notes = append(notes, fmt.Sprintf("Could not ask the phone for history: %v.", err))
		} else {
			notes = append(notes, fmt.Sprintf("Asked the phone for up to %d messages (%d pages) before message %s of %s.",
				pages*backfillPageSize, pages, anchor.ID, resp.AnchorTime))
			resp.Success = true
		}
	}
	if resp.AskedByID > 0 {
		resp.Success = true
	}
	notes = append(notes, "The phone must be online; its answers arrive within a minute or so and are stored as they come, "+
		"so read the chat again after that. History pages only reach back from the newest stored message: "+
		"a message newer than that comes back by id, or with a page counted back from the next message stored.")
	resp.Message = strings.Join(notes, " ")
	if !resp.Success {
		if anchor == nil && len(refs) == 0 {
			return resp, http.StatusNotFound
		}
		return resp, http.StatusConflict
	}
	return resp, http.StatusOK
}

// registerBackfillHandler adds POST /api/backfill, behind the bridge token.
func registerBackfillHandler(mux *http.ServeMux, client *whatsmeow.Client, store *MessageStore, sessionDB *sql.DB) {
	mux.HandleFunc("/api/backfill", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req BackfillRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		d := backfillDeps{
			b:       backfills,
			secrets: func(chats []string) ([]secretRef, error) { return sessionSecretRefs(sessionDB, chats) },
			resend:  resendRequester(client),
		}
		if client != nil && client.Store != nil && client.Store.LIDs != nil {
			d.lids = client.Store.LIDs
		}
		resp, status := startBackfill(r.Context(), store, d, req)
		fmt.Println("Backfill requested", resp.Success, resp.ChatJID, resp.AskedByID)
		writeJSON(w, status, resp)
	})
}
