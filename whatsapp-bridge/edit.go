package main

// Editing and deleting sent messages (kaperkunde/pcp#160): POST /api/edit and
// POST /api/revoke, behind the bridge token.
//
// Both act only on a message messages.db holds, which says whose it is and
// when it was sent. An edit is the owner's own text message, within
// WhatsApp's edit window (whatsmeow.EditWindow). A revoke ("delete for
// everyone") is the owner's own message, or, in a group where the owner is
// an admin, someone else's, as WhatsApp allows. WhatsApp does not echo either
// back to this device, so the stored message is changed here: an edit
// replaces its text, a revoke leaves "[message deleted]" with no media, as
// the other side sees it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// maxEditLength bounds an edit's text, as WhatsApp bounds a message's.
const maxEditLength = 65536

// deletedContent is what a deleted message reads as, also for one deleted by
// the other side (extractTextContent).
const deletedContent = "[message deleted]"

// EditMessageRequest is the body of POST /api/edit.
type EditMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Message   string `json:"message"`
}

// RevokeMessageRequest is the body of POST /api/revoke.
type RevokeMessageRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

// storedMessage is what an edit or a revoke needs to know of a message.
type storedMessage struct {
	Chat        types.JID
	Sender      string
	FromMe      bool
	Time        time.Time
	MediaType   string
	Placeholder bool
	Content     string
}

// errNotStored is returned for a message messages.db does not hold.
var errNotStored = errors.New("message not found in this chat; it must be in the message history (list_messages)")

// findMessage finds a message of chat (stored under either of its addresses).
func (store *MessageStore) findMessage(ctx context.Context, r lidResolver, chatJID, id string) (storedMessage, error) {
	var m storedMessage
	given, err := types.ParseJID(strings.TrimSpace(chatJID))
	if err != nil || given.User == "" {
		return m, fmt.Errorf("chat_jid must be a chat JID")
	}
	if strings.TrimSpace(id) == "" {
		return m, fmt.Errorf("message_id is required")
	}
	given = given.ToNonAD()
	chat := canonicalChatJID(ctx, r, given, types.EmptyJID)
	chats := []string{chat.String()}
	if other := otherAddress(ctx, r, chat); !other.IsEmpty() {
		chats = append(chats, other.String())
	} else if given != chat {
		chats = append(chats, given.String())
	}
	var stored string
	var mediaType sql.NullString
	var content sql.NullString
	err = store.db.QueryRow(`SELECT chat_jid, sender, is_from_me, timestamp, media_type, placeholder, content FROM messages
		WHERE id = ? AND chat_jid IN (?`+strings.Repeat(", ?", len(chats)-1)+`) LIMIT 1`,
		append([]any{id}, toAny(chats)...)...).
		Scan(&stored, &m.Sender, &m.FromMe, &m.Time, &mediaType, &m.Placeholder, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return m, errNotStored
	} else if err != nil {
		return m, fmt.Errorf("finding the message: %w", err)
	}
	if m.Chat, err = types.ParseJID(stored); err != nil {
		return m, fmt.Errorf("stored chat: %w", err)
	}
	m.MediaType, m.Content = mediaType.String, content.String
	return m, nil
}

// lidStoreOf is r as whatsmeow's LID store, or nil.
func lidStoreOf(r lidResolver) wastore.LIDStore {
	if s, ok := r.(wastore.LIDStore); ok {
		return s
	}
	return nil
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// checkEdit says why a message cannot be edited now, or nil.
func checkEdit(m storedMessage, text string, now time.Time) error {
	switch {
	case strings.TrimSpace(text) == "":
		return errors.New("the new text is empty; to remove a message use revoke_message")
	case len(text) > maxEditLength:
		return fmt.Errorf("the new text is longer than %d bytes", maxEditLength)
	case !m.FromMe:
		return errors.New("only your own messages can be edited")
	case m.Placeholder:
		return errors.New("this message is not in the history yet (only a placeholder); fetch it with request_chat_history first")
	case m.Content == deletedContent:
		return errors.New("this message was deleted")
	case m.MediaType != "":
		return errors.New("only text messages can be edited")
	case now.Sub(m.Time) > whatsmeow.EditWindow:
		return fmt.Errorf("WhatsApp allows edits only within %d minutes of sending; this message was sent %s ago",
			int(whatsmeow.EditWindow/time.Minute), now.Sub(m.Time).Round(time.Minute))
	}
	return nil
}

// isGroupAdmin reports whether the owner (own or ownLID) is an admin of a group.
func isGroupAdmin(info *types.GroupInfo, own, ownLID types.JID) bool {
	if info == nil {
		return false
	}
	for _, p := range info.Participants {
		if !p.IsAdmin && !p.IsSuperAdmin {
			continue
		}
		for _, j := range []types.JID{p.JID, p.LID, p.PhoneNumber} {
			if j.User == "" {
				continue
			}
			if (own.User != "" && j.User == own.User) || (ownLID.User != "" && j.User == ownLID.User) {
				return true
			}
		}
	}
	return false
}

// messageActions is what editing and revoking reach outside messages.db.
type messageActions struct {
	lids   lidResolver
	now    func() time.Time
	send   func(ctx context.Context, chat types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error)
	edit   func(chat types.JID, id string, content *waProto.Message) *waProto.Message
	revoke func(chat, sender types.JID, id string) *waProto.Message
	// groupInfo answers a group's participants (for the admin check).
	groupInfo func(ctx context.Context, chat types.JID) (*types.GroupInfo, error)
	own       func() (own, ownLID types.JID)
}

func clientActions(client *whatsmeow.Client) messageActions {
	a := messageActions{
		now: time.Now,
		send: func(ctx context.Context, chat types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
			if !client.IsConnected() {
				return whatsmeow.SendResponse{}, errors.New("not connected to WhatsApp")
			}
			return client.SendMessage(ctx, chat, msg)
		},
		edit: func(chat types.JID, id string, content *waProto.Message) *waProto.Message {
			return client.BuildEdit(chat, id, content)
		},
		revoke: func(chat, sender types.JID, id string) *waProto.Message {
			return client.BuildRevoke(chat, sender, id)
		},
		groupInfo: client.GetGroupInfo,
		own:       func() (types.JID, types.JID) { return ownJIDs(client) },
	}
	if client.Store != nil && client.Store.LIDs != nil {
		a.lids = client.Store.LIDs
	}
	return a
}

// editMessage edits one of the owner's text messages and stores the new text.
func editMessage(ctx context.Context, store *MessageStore, a messageActions, req EditMessageRequest) (int, string) {
	m, err := store.findMessage(ctx, a.lids, req.ChatJID, req.MessageID)
	if errors.Is(err, errNotStored) {
		return http.StatusNotFound, err.Error()
	} else if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if err := checkEdit(m, req.Message, a.now()); err != nil {
		return http.StatusConflict, err.Error()
	}
	msg := a.edit(m.Chat, req.MessageID, &waProto.Message{Conversation: proto.String(req.Message)})
	if _, err := a.send(ctx, m.Chat, msg); err != nil {
		return http.StatusBadGateway, fmt.Sprintf("Error sending the edit: %v", err)
	}
	if err := store.exec(`UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?`,
		req.Message, req.MessageID, m.Chat.String()); err != nil {
		return http.StatusOK, fmt.Sprintf("Message edited (but the history still has the old text: %v)", err)
	}
	return http.StatusOK, "Message edited"
}

// revokeMessage deletes a message for everyone and marks it deleted in the
// history: the owner's own, or someone else's in a group the owner admins.
func revokeMessage(ctx context.Context, store *MessageStore, a messageActions, req RevokeMessageRequest) (int, string) {
	m, err := store.findMessage(ctx, a.lids, req.ChatJID, req.MessageID)
	if errors.Is(err, errNotStored) {
		return http.StatusNotFound, err.Error()
	} else if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if m.Content == deletedContent && m.MediaType == "" {
		return http.StatusOK, "Message already deleted"
	}
	sender := types.EmptyJID // the owner's own
	if !m.FromMe {
		if m.Chat.Server != types.GroupServer {
			return http.StatusConflict, "only your own messages can be deleted for everyone here; in a group, an admin can delete others' messages"
		}
		info, err := a.groupInfo(ctx, m.Chat)
		if err != nil {
			return http.StatusBadGateway, fmt.Sprintf("Error checking the group's admins: %v", err)
		}
		own, ownLID := a.own()
		if !isGroupAdmin(info, own, ownLID) {
			return http.StatusConflict, "only a group admin can delete someone else's message for everyone"
		}
		if sender, err = resolveStoredSender(ctx, lidStoreOf(a.lids), m.Sender); err != nil {
			return http.StatusConflict, fmt.Sprintf("Error finding the message's sender: %v", err)
		}
	}
	if _, err := a.send(ctx, m.Chat, a.revoke(m.Chat, sender, req.MessageID)); err != nil {
		return http.StatusBadGateway, fmt.Sprintf("Error deleting the message: %v", err)
	}
	if err := store.exec(`UPDATE messages SET content = ?, media_type = NULL, filename = NULL, url = NULL,
		media_key = NULL, file_sha256 = NULL, file_enc_sha256 = NULL, file_length = 0, placeholder = 0
		WHERE id = ? AND chat_jid = ?`, deletedContent, req.MessageID, m.Chat.String()); err != nil {
		return http.StatusOK, fmt.Sprintf("Message deleted for everyone (but the history still shows it: %v)", err)
	}
	return http.StatusOK, "Message deleted for everyone"
}

// registerEditHandlers adds POST /api/edit and POST /api/revoke.
func registerEditHandlers(mux *http.ServeMux, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/edit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req EditMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		status, msg := editMessage(r.Context(), store, clientActions(client), req)
		fmt.Println("Edit requested", status)
		writeJSON(w, status, SendMessageResponse{Success: status == http.StatusOK, Message: msg})
	})
	mux.HandleFunc("/api/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req RevokeMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		status, msg := revokeMessage(r.Context(), store, clientActions(client), req)
		fmt.Println("Revoke requested", status)
		writeJSON(w, status, SendMessageResponse{Success: status == http.StatusOK, Message: msg})
	})
}
