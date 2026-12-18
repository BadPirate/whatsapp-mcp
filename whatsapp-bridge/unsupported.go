package main

// Messages the bridge cannot read yet (kaperkunde/pcp#219).
//
// A person's message whose shape extractTextContent does not know used to be
// stored as a bare "[unsupported message]", and which shape it was lived only
// in a log line that rolls out of the container's log within the hour. Now:
//
//   - the placeholder itself names the populated protobuf fields
//     ("[unsupported message: albumMessage]"), so the type survives in the
//     database where it can be read days later;
//   - before giving up, any text field found anywhere in the message is taken
//     (a business template or a new wrapper still carries its words);
//   - the owner's phone is asked once for its own copy of the message
//     (whatsmeow's placeholder resend), which replaces the placeholder under
//     the same ID when it comes back readable. Recent placeholders already in
//     the database are asked for once after the bridge connects.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// unsupportedPrefix starts every placeholder for a message of a shape the
// bridge does not read.
const unsupportedPrefix = "[unsupported message"

// describeMessage names the populated fields of a message, in field order,
// with the fields of a wrapped message in braces ("associatedChildMessage
// {imageMessage}") and a message association's type, so an unsupported
// message can be told apart from the placeholder alone.
func describeMessage(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}
	return strings.Join(describeFields(msg.ProtoReflect(), 0), ", ")
}

func describeFields(m protoreflect.Message, depth int) []string {
	var out []string
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if !m.Has(fd) {
			continue
		}
		name := string(fd.Name())
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() || depth >= 2 {
			out = append(out, name)
			continue
		}
		inner := m.Get(fd).Message()
		switch {
		case name == "messageContextInfo":
			if a := inner.Interface().(*waE2E.MessageContextInfo).GetMessageAssociation(); a != nil {
				name += "{association=" + a.GetAssociationType().String() + "}"
			}
		default:
			// A wrapper (FutureProofMessage, ephemeral, view-once, ...) holds
			// the real message in a field named "message".
			if mf := inner.Descriptor().Fields().ByName("message"); mf != nil && inner.Has(mf) && mf.Kind() == protoreflect.MessageKind {
				if parts := describeFields(inner.Get(mf).Message(), depth+1); len(parts) > 0 {
					name += "{" + strings.Join(parts, ", ") + "}"
				}
			}
		}
		out = append(out, name)
	}
	return out
}

// textFieldNames are the string fields that hold words a person wrote or a
// business sent, in the message types seen so far.
var textFieldNames = map[string]bool{
	"conversation": true, "text": true, "caption": true, "contentText": true,
	"hydratedContentText": true, "hydratedTitleText": true, "title": true,
	"description": true, "footerText": true, "hydratedFooterText": true,
}

// textSkipFields are never searched: a quoted message's words are not this
// message's, and key material is not text.
var textSkipFields = map[string]bool{
	"contextInfo": true, "messageContextInfo": true, "quotedMessage": true,
	"senderKeyDistributionMessage": true, "fastRatchetKeySenderKeyDistributionMessage": true,
	"protocolMessage": true, "secretEncryptedMessage": true,
}

// findAnyText collects the distinct text fields anywhere in a message, in
// field order, for a message whose type extractTextContent does not know.
func findAnyText(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}
	var found []string
	seen := map[string]bool{}
	var walk func(m protoreflect.Message, depth int)
	walk = func(m protoreflect.Message, depth int) {
		if depth > 6 || len(found) >= 8 {
			return
		}
		fields := m.Descriptor().Fields()
		for i := 0; i < fields.Len(); i++ {
			fd := fields.Get(i)
			name := string(fd.Name())
			if !m.Has(fd) || textSkipFields[name] || fd.IsMap() {
				continue
			}
			switch {
			case fd.Kind() == protoreflect.StringKind && !fd.IsList() && textFieldNames[name]:
				if t := strings.TrimSpace(m.Get(fd).String()); t != "" && !seen[t] {
					seen[t] = true
					found = append(found, t)
				}
			case fd.Kind() == protoreflect.MessageKind && !fd.IsList():
				walk(m.Get(fd).Message(), depth+1)
			}
		}
	}
	walk(msg.ProtoReflect(), 0)
	return strings.Join(found, "\n")
}

// unreadableContent decides what to store for a message from which neither
// text nor media was extracted: nothing (protocol plumbing), the text found
// anywhere in it, or a placeholder naming its fields.
func unreadableContent(msg *waProto.Message) (content string, placeholder, store bool) {
	if !hasUserVisiblePayload(msg) {
		return "", false, false
	}
	if text := findAnyText(msg); text != "" {
		return text, false, true
	}
	if desc := describeMessage(msg); desc != "" {
		return fmt.Sprintf("%s: %s]", unsupportedPrefix, desc), true, true
	}
	return unsupportedPrefix + "]", true, true
}

// associationNote says what a message associated with another one is: the
// HD copy WhatsApp uploads after the quick one, or a motion photo's video.
// An album's own photos need no note.
func associationNote(msg *waProto.Message) string {
	a := msg.GetMessageContextInfo().GetMessageAssociation()
	if a == nil {
		a = msg.GetAssociatedChildMessage().GetMessage().GetMessageContextInfo().GetMessageAssociation()
	}
	if a == nil {
		return ""
	}
	parent := "an earlier message"
	if id := a.GetParentMessageKey().GetID(); id != "" {
		parent = "message " + id
	}
	switch a.GetAssociationType() {
	case waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD,
		waE2E.MessageAssociation_HEVC_VIDEO_DUAL_UPLOAD, waE2E.MessageAssociation_AV1_VIDEO_DUAL_UPLOAD,
		waE2E.MessageAssociation_STREAMED_HD_VIDEO_DUAL_UPLOAD:
		return fmt.Sprintf("[HD copy of %s]", parent)
	case waE2E.MessageAssociation_MOTION_PHOTO:
		return fmt.Sprintf("[motion photo video of %s]", parent)
	}
	return ""
}

// albumText is the content of an album's header message, which carries no
// media itself: its photos and videos follow as messages of their own.
func albumText(a *waE2E.AlbumMessage) string {
	var parts []string
	if n := a.GetExpectedImageCount(); n > 0 {
		parts = append(parts, plural(n, "photo"))
	}
	if n := a.GetExpectedVideoCount(); n > 0 {
		parts = append(parts, plural(n, "video"))
	}
	if len(parts) == 0 {
		return "[album]"
	}
	return "[album: " + strings.Join(parts, ", ") + "]"
}

func plural(n uint32, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// phoneRequests remembers which messages the phone was asked for, so each is
// asked for once per run of the bridge.
var phoneRequests sync.Map

// requestFromPhone asks the owner's phone to send its copy of a message this
// device could not read. The answer arrives as an ordinary message event with
// UnavailableRequestID set and replaces the placeholder (same ID and chat).
func requestFromPhone(client *whatsmeow.Client, chat, sender types.JID, id string, logger waLog.Logger) bool {
	if client == nil || id == "" || chat.IsEmpty() {
		return false
	}
	if _, asked := phoneRequests.LoadOrStore(id, true); asked {
		return false
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.SendPeerMessage(ctx, client.BuildUnavailableMessageRequest(chat, sender, id)); err != nil {
			logger.Warnf("Failed to ask the phone for message %s: %v", id, err)
			return
		}
		logger.Infof("Asked the phone for its copy of placeholder message %s in %s", id, chat)
	}()
	return true
}

// Recent placeholders are asked for once per run, a few at a time.
const (
	rerequestMaxAge   = 30 * 24 * time.Hour
	rerequestMaxCount = 20
	rerequestSpacing  = 2 * time.Second
)

var rerequestOnce sync.Once

// unsupportedToRerequest lists the recent placeholders in direct chats, newest
// first: messages of a shape not understood, and messages this device could
// not decrypt or was told were unavailable (often the owner's own, sent from
// the phone), which whatsmeow's retry did not bring before the bridge stopped.
// The phone's copy replaces each. A group's placeholder is left out: its
// sender's address is not kept whole.
func (store *MessageStore) unsupportedToRerequest(now time.Time) ([]rerequest, error) {
	rows, err := store.db.Query(`SELECT id, chat_jid, sender, is_from_me, timestamp FROM messages
		WHERE placeholder = 1 ORDER BY timestamp DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rerequest
	for rows.Next() && len(out) < rerequestMaxCount {
		var id, chatJID, sender string
		var fromMe bool
		var ts time.Time
		if err := rows.Scan(&id, &chatJID, &sender, &fromMe, &ts); err != nil {
			return nil, err
		}
		if now.Sub(ts) > rerequestMaxAge {
			break
		}
		chat, err := types.ParseJID(chatJID)
		if err != nil || (chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer) {
			continue
		}
		r := rerequest{id: id, chat: chat}
		if !fromMe && sender != "" {
			r.sender = types.NewJID(sender, chat.Server)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// placeholderTime is the time of the placeholder stored for a message, or
// fallback when there is none.
func (store *MessageStore) placeholderTime(id, chatJID string, fallback time.Time) time.Time {
	var ts time.Time
	if err := store.db.QueryRow(`SELECT timestamp FROM messages WHERE id = ? AND chat_jid = ? AND placeholder = 1`,
		id, chatJID).Scan(&ts); err != nil || ts.IsZero() {
		return fallback
	}
	return ts
}

type rerequest struct {
	id     string
	chat   types.JID
	sender types.JID
}

// rerequestRecentUnsupported asks the phone for the recent placeholders
// already in the database, once per run.
func rerequestRecentUnsupported(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	rerequestOnce.Do(func() {
		list, err := store.unsupportedToRerequest(time.Now())
		if err != nil {
			logger.Warnf("Failed to list unsupported messages to ask for again: %v", err)
			return
		}
		for i, r := range list {
			if i > 0 {
				time.Sleep(rerequestSpacing)
			}
			requestFromPhone(client, r.chat, r.sender, r.id, logger)
		}
	})
}
