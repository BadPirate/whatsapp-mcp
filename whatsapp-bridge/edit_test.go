package main

// Editing and deleting sent messages. Every JID and text here is made up.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

var testGroup = types.NewJID("120000000000000009", types.GroupServer)

type sentAction struct {
	chat types.JID
	msg  *waProto.Message
}

// testActions builds real edit and revoke messages with a test client and
// records what would be sent.
func testActions(t *testing.T, now time.Time, admins ...types.JID) (messageActions, *[]sentAction) {
	client := newTestClient(t)
	var sent []sentAction
	a := clientActions(client)
	a.lids = testLIDBook{}
	a.now = func() time.Time { return now }
	a.send = func(_ context.Context, chat types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
		sent = append(sent, sentAction{chat, msg})
		return whatsmeow.SendResponse{ID: "SENT"}, nil
	}
	a.groupInfo = func(_ context.Context, chat types.JID) (*types.GroupInfo, error) {
		info := &types.GroupInfo{JID: chat}
		info.Participants = append(info.Participants, types.GroupParticipant{JID: testContactLID})
		for _, j := range admins {
			info.Participants = append(info.Participants, types.GroupParticipant{JID: j, IsAdmin: true})
		}
		return info, nil
	}
	return a, &sent
}

func content(t *testing.T, s *MessageStore, id string) string {
	t.Helper()
	r, ok := readMessage(t, s, id)
	if !ok {
		t.Fatalf("%s not stored", id)
	}
	return r.content
}

func TestEditMessage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	lid := testContactLID.String()
	s.StoreChat(lid, "Alex", now)
	s.StoreMessage("MINE", lid, testOwn.User, "first try", now.Add(-5*time.Minute), true, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("OLD", lid, testOwn.User, "long ago", now.Add(-whatsmeow.EditWindow-time.Minute), true, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("THEIRS", lid, testContactLID.User, "their text", now.Add(-time.Minute), false, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("PHOTO", lid, testOwn.User, "", now.Add(-time.Minute), true, "image", "a.jpg", "", nil, nil, nil, 10, "")

	a, sent := testActions(t, now)
	// By phone number: the chat is found under its LID.
	status, msg := editMessage(ctx, s, a, EditMessageRequest{ChatJID: testContactPN.String(), MessageID: "MINE", Message: "second try"})
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, msg)
	}
	if len(*sent) != 1 || (*sent)[0].chat != testContactLID {
		t.Fatalf("sent = %+v", *sent)
	}
	p := (*sent)[0].msg.GetEditedMessage().GetMessage().GetProtocolMessage()
	if p.GetType() != waProto.ProtocolMessage_MESSAGE_EDIT || p.GetKey().GetID() != "MINE" || !p.GetKey().GetFromMe() ||
		p.GetEditedMessage().GetConversation() != "second try" {
		t.Errorf("edit = %+v", p)
	}
	if got := content(t, s, "MINE"); got != "second try" {
		t.Errorf("stored %q", got)
	}

	for name, req := range map[string]EditMessageRequest{
		"too late":   {ChatJID: lid, MessageID: "OLD", Message: "x"},
		"not mine":   {ChatJID: lid, MessageID: "THEIRS", Message: "x"},
		"media":      {ChatJID: lid, MessageID: "PHOTO", Message: "x"},
		"empty":      {ChatJID: lid, MessageID: "MINE", Message: "  "},
		"not stored": {ChatJID: lid, MessageID: "NOPE", Message: "x"},
		"bad chat":   {ChatJID: "", MessageID: "MINE", Message: "x"},
		"too long":   {ChatJID: lid, MessageID: "MINE", Message: strings.Repeat("x", maxEditLength+1)},
	} {
		*sent = nil
		if status, msg := editMessage(ctx, s, a, req); status == http.StatusOK || len(*sent) != 0 {
			t.Errorf("%s: %d %s, sent %d", name, status, msg, len(*sent))
		}
	}
	if got := content(t, s, "THEIRS"); got != "their text" {
		t.Errorf("refused edit changed the history: %q", got)
	}

	// A failed send leaves the history as it was.
	a.send = func(context.Context, types.JID, *waProto.Message) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{}, errors.New("offline")
	}
	if status, _ := editMessage(ctx, s, a, EditMessageRequest{ChatJID: lid, MessageID: "MINE", Message: "third"}); status == http.StatusOK {
		t.Error("failed send answered OK")
	}
	if got := content(t, s, "MINE"); got != "second try" {
		t.Errorf("history changed by a failed edit: %q", got)
	}
}

func TestRevokeMessage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	lid := testContactLID.String()
	group := testGroup.String()
	s.StoreChat(lid, "Alex", now)
	s.StoreChat(group, "Club", now)
	s.StoreMessage("MINE", lid, testOwn.User, "oops", now, true, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("PHOTO", lid, testOwn.User, "caption", now, true, "image", "a.jpg", "u", []byte{1}, []byte{2}, []byte{3}, 10, "")
	s.StoreMessage("THEIRS", lid, testContactLID.User, "their text", now, false, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("G-THEIRS", group, testContactLID.String(), "group text", now, false, "", "", "", nil, nil, nil, 0, "")
	s.StoreMessage("G-MINE", group, testOwn.User, "my group text", now, true, "", "", "", nil, nil, nil, 0, "")

	a, sent := testActions(t, now) // not an admin
	if status, msg := revokeMessage(ctx, s, a, RevokeMessageRequest{ChatJID: lid, MessageID: "MINE"}); status != http.StatusOK {
		t.Fatalf("%d %s", status, msg)
	}
	p := (*sent)[0].msg.GetProtocolMessage()
	if p.GetType() != waProto.ProtocolMessage_REVOKE || p.GetKey().GetID() != "MINE" || !p.GetKey().GetFromMe() {
		t.Errorf("revoke = %+v", p)
	}
	if got := content(t, s, "MINE"); got != deletedContent {
		t.Errorf("stored %q", got)
	}
	// A media message loses its media in the history too.
	if status, _ := revokeMessage(ctx, s, a, RevokeMessageRequest{ChatJID: lid, MessageID: "PHOTO"}); status != http.StatusOK {
		t.Fatal("photo not revoked")
	}
	if r, _ := readMessage(t, s, "PHOTO"); r.content != deletedContent || r.mediaType != "" {
		t.Errorf("photo = %+v", r)
	}
	// Deleting it again sends nothing.
	*sent = nil
	if status, _ := revokeMessage(ctx, s, a, RevokeMessageRequest{ChatJID: lid, MessageID: "MINE"}); status != http.StatusOK || len(*sent) != 0 {
		t.Errorf("second revoke: %d, sent %d", status, len(*sent))
	}

	// Someone else's: never in a direct chat, in a group only as an admin.
	for name, req := range map[string]RevokeMessageRequest{
		"direct, theirs":       {ChatJID: lid, MessageID: "THEIRS"},
		"group, not an admin":  {ChatJID: group, MessageID: "G-THEIRS"},
		"not stored":           {ChatJID: lid, MessageID: "NOPE"},
		"not stored elsewhere": {ChatJID: group, MessageID: "MINE"},
	} {
		*sent = nil
		if status, msg := revokeMessage(ctx, s, a, req); status == http.StatusOK || len(*sent) != 0 {
			t.Errorf("%s: %d %s, sent %d", name, status, msg, len(*sent))
		}
	}
	if got := content(t, s, "G-THEIRS"); got != "group text" {
		t.Errorf("refused revoke changed the history: %q", got)
	}
	// The owner's own message in a group needs no admin.
	*sent = nil
	if status, _ := revokeMessage(ctx, s, a, RevokeMessageRequest{ChatJID: group, MessageID: "G-MINE"}); status != http.StatusOK || len(*sent) != 1 {
		t.Errorf("own group message: %d", status)
	}

	// As an admin (by LID), someone else's group message names its sender.
	admin, sent2 := testActions(t, now, testOwnLID)
	if status, msg := revokeMessage(ctx, s, admin, RevokeMessageRequest{ChatJID: group, MessageID: "G-THEIRS"}); status != http.StatusOK {
		t.Fatalf("admin: %d %s", status, msg)
	}
	k := (*sent2)[0].msg.GetProtocolMessage().GetKey()
	if k.GetFromMe() || k.GetParticipant() != testContactLID.String() || k.GetRemoteJID() != group {
		t.Errorf("admin key = %+v", k)
	}
	if got := content(t, s, "G-THEIRS"); got != deletedContent {
		t.Errorf("stored %q", got)
	}
}

func TestIsGroupAdmin(t *testing.T) {
	info := &types.GroupInfo{Participants: []types.GroupParticipant{
		{JID: testContactLID, IsAdmin: true},
		{JID: testOwnLID, PhoneNumber: testOwn},
	}}
	if isGroupAdmin(info, testOwn, testOwnLID) {
		t.Error("a member is not an admin")
	}
	info.Participants[1].IsSuperAdmin = true
	if !isGroupAdmin(info, testOwn, types.EmptyJID) {
		t.Error("the owner by phone number is a super admin")
	}
	if isGroupAdmin(nil, testOwn, testOwnLID) {
		t.Error("no group info")
	}
}
