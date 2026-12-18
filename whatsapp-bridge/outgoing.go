package main

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Messages sent through the bridge (lharries/whatsapp-mcp#97).
//
// WhatsApp does not echo a message back to the device that sent it: whatsmeow
// raises no events.Message for what this client sends, and the owner's other
// devices get it, not this one. Before this, a message sent with send_message,
// send_file, send_audio_message or react_to_message was delivered but never
// written to messages.db, so list_messages showed only the other side.
//
// The sent message is stored from what was sent, through the same extraction as
// received messages, under the chat every other message of that contact is
// stored under (canonicalChatJID: the LID once one is known), so a phone
// number given as the recipient does not split the conversation.

// sentChatJID is the chat a message sent to recipient is stored under.
func sentChatJID(ctx context.Context, r lidResolver, recipient types.JID) types.JID {
	return canonicalChatJID(ctx, r, recipient.ToNonAD(), types.EmptyJID)
}

// saveSentMessage stores a message this client sent. ownUser is the user part
// of the owner's own JID, stored as the sender as history sync does; name is
// the chat's name, or "" to keep the name it has. It returns the chat it was
// stored under.
func (store *MessageStore) saveSentMessage(ctx context.Context, r lidResolver, ownUser, name string,
	recipient types.JID, msg *waProto.Message, id types.MessageID, ts time.Time) (string, error) {
	if id == "" {
		return "", fmt.Errorf("sent message has no id")
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	chatJID := sentChatJID(ctx, r, recipient).String()

	content := extractTextContent(msg)
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg)
	if content == "" && mediaType == "" {
		// Nothing a person would read (storeMessage would drop it anyway).
		return chatJID, nil
	}

	if err := store.StoreChat(chatJID, name, ts); err != nil {
		return chatJID, fmt.Errorf("store chat: %w", err)
	}
	if err := store.StoreMessage(string(id), chatJID, ownUser, content, ts, true,
		mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
		extractQuotedMessageID(msg)); err != nil {
		return chatJID, fmt.Errorf("store message: %w", err)
	}
	return chatJID, nil
}

// storeSentMessage stores what sendWhatsAppMessage or sendReaction just sent.
// The send itself succeeded, so a failure here is returned as a note for the
// caller's answer, not as a failed send: sending again would send it twice.
func storeSentMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient types.JID,
	msg *waProto.Message, resp whatsmeow.SendResponse) string {
	if messageStore == nil || client == nil || client.Store == nil || client.Store.ID == nil {
		return ""
	}
	ctx := context.Background()
	chat := sentChatJID(ctx, client.Store.LIDs, recipient)
	name := ""
	// A chat seen for the first time gets the contact's or group's name.
	var known int
	if messageStore.db.QueryRow(`SELECT 1 FROM chats WHERE jid = ?`, chat.String()).Scan(&known) != nil {
		name = GetChatName(client, messageStore, chat, chat.String(), nil, "", waLog.Noop)
	}
	if _, err := messageStore.saveSentMessage(ctx, client.Store.LIDs, client.Store.ID.User, name,
		recipient, msg, resp.ID, resp.Timestamp); err != nil {
		fmt.Printf("Warning: sent message %s was not stored: %v\n", resp.ID, err)
		return fmt.Sprintf(" (sent, but not saved to the message history: %v)", err)
	}
	return ""
}
