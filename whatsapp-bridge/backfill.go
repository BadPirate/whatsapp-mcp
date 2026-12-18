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
	asked     time.Time
	pages     int // answers received
	received  int // messages the answers carried
	stored    int // of those, stored
}

// backfiller keeps the running backfills, one per chat, in memory.
type backfiller struct {
	mu   sync.Mutex
	jobs map[string]*backfillJob
	// send asks the phone for count messages before anchor.
	send func(anchor historyAnchor, count int) error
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
	if err := b.send(anchor, backfillPageSize); err != nil {
		return err
	}
	b.jobs[chat] = &backfillJob{pagesLeft: pages - 1, anchorID: anchor.ID, asked: b.clock()}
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
	if err := b.send(*oldest, backfillPageSize); err != nil {
		delete(b.jobs, chat)
		b.log("Backfill of %s stopped after %d pages: %v", chat, job.pages, err)
		return
	}
	job.pagesLeft--
	job.anchorID = oldest.ID
	job.asked = b.clock()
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

// historyRequest is the on-demand history request for count messages before a.
func historyRequest(client *whatsmeow.Client, a historyAnchor, count int) *waE2E.Message {
	return client.BuildHistorySyncRequest(&types.MessageInfo{
		MessageSource: types.MessageSource{Chat: a.Chat, IsFromMe: a.FromMe},
		ID:            a.ID,
		Timestamp:     a.Time,
	}, count)
}

// historyRequestSender sends on-demand history requests to the owner's phone.
func historyRequestSender(client *whatsmeow.Client) func(historyAnchor, int) error {
	return func(a historyAnchor, count int) error {
		if !client.IsConnected() {
			return errors.New("not connected to WhatsApp")
		}
		ctx, cancel := context.WithTimeout(context.Background(), backfillSendTimeout)
		defer cancel()
		if _, err := client.SendPeerMessage(ctx, historyRequest(client, a, count)); err != nil {
			return fmt.Errorf("asking the phone for history: %w", err)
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
}

// BackfillResponse is the answer of POST /api/backfill.
type BackfillResponse struct {
	Success         bool   `json:"success"`
	Message         string `json:"message"`
	ChatJID         string `json:"chat_jid,omitempty"`
	AnchorMessageID string `json:"anchor_message_id,omitempty"`
	AnchorTime      string `json:"anchor_time,omitempty"`
}

// startBackfill resolves the chat, finds the anchor and asks for the first page.
func startBackfill(ctx context.Context, r lidResolver, store *MessageStore, b *backfiller, req BackfillRequest) (BackfillResponse, int) {
	given, err := types.ParseJID(strings.TrimSpace(req.ChatJID))
	if err != nil || given.User == "" {
		return BackfillResponse{Message: "chat_jid must be a chat JID, such as 123@lid, 31612345678@s.whatsapp.net or 123-456@g.us"}, http.StatusBadRequest
	}
	given = given.ToNonAD()
	chat := canonicalChatJID(ctx, r, given, types.EmptyJID)
	jids := []string{chat.String()}
	if given != chat {
		jids = append(jids, given.String())
	}
	pages := req.Pages
	if pages == 0 {
		pages = backfillDefaultPages
	}
	if pages < 1 || pages > backfillMaxPages {
		return BackfillResponse{Message: fmt.Sprintf("pages must be between 1 and %d", backfillMaxPages)}, http.StatusBadRequest
	}
	if s := b.status(chat.String()); s != "" {
		return BackfillResponse{Message: "A backfill of this chat is already running: " + s, ChatJID: chat.String()}, http.StatusConflict
	}

	anchor, err := store.historyAnchorFor(jids, strings.TrimSpace(req.BeforeMessageID))
	if errors.Is(err, sql.ErrNoRows) {
		if req.BeforeMessageID != "" {
			return BackfillResponse{Message: "before_message_id is not a stored message of this chat", ChatJID: chat.String()}, http.StatusNotFound
		}
		return BackfillResponse{Message: "No message of this chat is stored yet to count back from; send or receive one first", ChatJID: chat.String()}, http.StatusNotFound
	} else if err != nil {
		return BackfillResponse{Message: fmt.Sprintf("Error finding the chat's messages: %v", err)}, http.StatusInternalServerError
	}

	if err := b.start(chat.String(), *anchor, pages); errors.Is(err, errBackfillRunning) {
		return BackfillResponse{Message: err.Error(), ChatJID: chat.String()}, http.StatusConflict
	} else if err != nil {
		return BackfillResponse{Message: fmt.Sprintf("Could not ask the phone: %v", err), ChatJID: chat.String()}, http.StatusBadGateway
	}
	return BackfillResponse{
		Success: true,
		Message: fmt.Sprintf("Asked the phone for up to %d messages (%d pages) before message %s of %s. "+
			"The phone must be online; its answers arrive within a minute or so and are stored as they come, "+
			"so read the chat again after that.",
			pages*backfillPageSize, pages, anchor.ID, anchor.Time.UTC().Format(time.RFC3339)),
		ChatJID:         chat.String(),
		AnchorMessageID: anchor.ID,
		AnchorTime:      anchor.Time.UTC().Format(time.RFC3339),
	}, http.StatusOK
}

// registerBackfillHandler adds POST /api/backfill, behind the bridge token.
func registerBackfillHandler(mux *http.ServeMux, client *whatsmeow.Client, store *MessageStore) {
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
		var lids lidResolver
		if client != nil && client.Store != nil && client.Store.LIDs != nil {
			lids = client.Store.LIDs
		}
		resp, status := startBackfill(r.Context(), lids, store, backfills, req)
		fmt.Println("Backfill requested", resp.Success, resp.ChatJID)
		writeJSON(w, status, resp)
	})
}
