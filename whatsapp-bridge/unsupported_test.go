package main

import (
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

func hdChild(assoc waE2E.MessageAssociation_AssociationType, parent string, inner *waProto.Message) *waProto.Message {
	return &waProto.Message{
		AssociatedChildMessage: &waE2E.FutureProofMessage{Message: inner},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType:  assoc.Enum(),
			ParentMessageKey: &waCommon.MessageKey{ID: ptr(parent)},
		}},
	}
}

// kaperkunde/pcp#219: a burst of two photos came with three placeholders —
// the album's header and the photos' HD copies.
func TestAlbumAndHDCopiesAreRead(t *testing.T) {
	album := &waProto.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: new(uint32(2))}}
	if got := extractTextContent(album); got != "[album: 2 photos]" {
		t.Errorf("album = %q", got)
	}
	mixed := &waProto.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: new(uint32(1)), ExpectedVideoCount: new(uint32(3))}}
	if got := extractTextContent(mixed); got != "[album: 1 photo, 3 videos]" {
		t.Errorf("mixed album = %q", got)
	}

	hd := hdChild(waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, "3ACFDAC330ADF2C2251A",
		&waProto.Message{ImageMessage: &waProto.ImageMessage{URL: ptr("https://mmg.whatsapp.net/x")}})
	if got := extractTextContent(hd); got != "[HD copy of message 3ACFDAC330ADF2C2251A]" {
		t.Errorf("hd copy text = %q", got)
	}
	if mt, _, url, _, _, _, _ := extractMediaInfo(hd); mt != "image" || url == "" {
		t.Errorf("hd copy media = %q %q", mt, url)
	}

	captioned := hdChild(waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD, "P",
		&waProto.Message{VideoMessage: &waProto.VideoMessage{Caption: ptr("the leak")}})
	if got := extractTextContent(captioned); got != "[HD copy of message P] the leak" {
		t.Errorf("captioned hd copy = %q", got)
	}

	motion := hdChild(waE2E.MessageAssociation_MOTION_PHOTO, "Q", &waProto.Message{VideoMessage: &waProto.VideoMessage{}})
	if got := extractTextContent(motion); got != "[motion photo video of message Q]" {
		t.Errorf("motion photo = %q", got)
	}
	if mt, _, _, _, _, _, _ := extractMediaInfo(motion); mt != "video" {
		t.Errorf("motion photo media = %q", mt)
	}

	// An album's own photos are photos, with no note.
	inAlbum := &waProto.Message{
		ImageMessage: &waProto.ImageMessage{Caption: ptr("kitchen")},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			AssociationType: waE2E.MessageAssociation_MEDIA_ALBUM.Enum(),
		}},
	}
	if got := extractTextContent(inAlbum); got != "kitchen" {
		t.Errorf("album photo = %q", got)
	}
}

func TestVideoNotesAndWrappersAreRead(t *testing.T) {
	ptv := &waProto.Message{PtvMessage: &waProto.VideoMessage{URL: ptr("https://mmg.whatsapp.net/v")}}
	if mt, _, _, _, _, _, _ := extractMediaInfo(ptv); mt != "video" {
		t.Errorf("video note media = %q", mt)
	}
	instant := &waProto.Message{InstantImageMessage: &waProto.ImageMessage{Caption: ptr("now")}}
	if mt, _, _, _, _, _, _ := extractMediaInfo(instant); mt != "image" || extractTextContent(instant) != "now" {
		t.Errorf("instant image = %q %q", mt, extractTextContent(instant))
	}
	spoiler := &waProto.Message{SpoilerMessage: &waE2E.FutureProofMessage{Message: &waProto.Message{Conversation: ptr("hidden words")}}}
	if got := extractTextContent(spoiler); got != "hidden words" {
		t.Errorf("spoiler = %q", got)
	}
}

func TestTemplateMessageTextIsRead(t *testing.T) {
	tm := &waProto.Message{TemplateMessage: &waE2E.TemplateMessage{
		HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{HydratedContentText: ptr("Pump replacement €620 incl. VAT")},
	}}
	if got := extractTextContent(tm); got != "Pump replacement €620 incl. VAT" {
		t.Errorf("template = %q", got)
	}
}

func TestUnreadableContent(t *testing.T) {
	// Plumbing is not stored.
	if _, _, store := unreadableContent(&waProto.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}); store {
		t.Error("plumbing stored")
	}

	// Words anywhere in an unknown shape are taken, but never a quoted
	// message's.
	product := &waProto.Message{ProductMessage: &waE2E.ProductMessage{
		Product: &waE2E.ProductMessage_ProductSnapshot{Title: ptr("Boiler"), Description: ptr("80 litres")},
		Body:    ptr("ignored: not a text field name"),
	}}
	if c, ph, store := unreadableContent(product); !store || ph || c != "Boiler\n80 litres" {
		t.Errorf("product = %q %v %v", c, ph, store)
	}

	// What has no words is a placeholder naming its fields.
	ph := &waProto.Message{
		PlaceholderMessage: &waE2E.PlaceholderMessage{Type: waE2E.PlaceholderMessage_MASK_LINKED_DEVICES.Enum()},
		MessageContextInfo: &waE2E.MessageContextInfo{},
	}
	c, isPh, store := unreadableContent(ph)
	if !store || !isPh || c != "[unsupported message: messageContextInfo, placeholderMessage]" {
		t.Errorf("placeholder = %q %v %v", c, isPh, store)
	}
	if !strings.HasPrefix(c, unsupportedPrefix) {
		t.Error("prefix")
	}
}

func TestDescribeMessageNamesWrappedFields(t *testing.T) {
	m := hdChild(waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, "P", &waProto.Message{ImageMessage: &waProto.ImageMessage{}})
	got := describeMessage(m)
	want := "messageContextInfo{association=HD_IMAGE_DUAL_UPLOAD}, associatedChildMessage{imageMessage}"
	if got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}
}

func TestUnsupportedToRerequest(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UTC()
	for _, chat := range []string{"100000000000004@lid", "31600000000@s.whatsapp.net", "1203630@g.us", "1@lid", "2@lid"} {
		if err := s.StoreChat(chat, chat, now); err != nil {
			t.Fatal(err)
		}
	}
	s.StorePlaceholder("NEW", "100000000000004@lid", "100000000000004", "[unsupported message: placeholderMessage]", now.Add(-time.Hour), false)
	s.StorePlaceholder("MINE", "31600000000@s.whatsapp.net", "31611111111", "[unsupported message]", now.Add(-2*time.Hour), true)
	s.StorePlaceholder("GROUP", "1203630@g.us", "999", "[unsupported message]", now.Add(-time.Hour), false)
	s.StorePlaceholder("OLD", "1@lid", "1", "[unsupported message]", now.Add(-40*24*time.Hour), false)
	// A message that could not be decrypted is asked for too: the phone's copy
	// is the only way back once whatsmeow's own retry is over.
	s.StorePlaceholder("UNDEC", "2@lid", "2", "[message could not be decrypted yet]", now, false)
	// A real message is not a placeholder.
	s.StoreMessage("REAL", "2@lid", "2", "hello", now, false, "", "", "", nil, nil, nil, 0, "")

	list, err := s.unsupportedToRerequest(now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range list {
		ids = append(ids, r.id)
	}
	if strings.Join(ids, ",") != "UNDEC,NEW,MINE" {
		t.Fatalf("ids = %v", ids)
	}
	if list[1].sender != types.NewJID("100000000000004", types.HiddenUserServer) {
		t.Errorf("sender = %v", list[1].sender)
	}
	if !list[2].sender.IsEmpty() {
		t.Errorf("own message sender = %v, want empty (from me)", list[2].sender)
	}
}

func TestRequestFromPhoneNeedsAClient(t *testing.T) {
	// Without a client nothing is sent, and nothing is remembered.
	if requestFromPhone(nil, types.NewJID("1", types.HiddenUserServer), types.EmptyJID, "X", nil) {
		t.Error("asked without a client")
	}
}

func TestPhoneCopyKeepsPlaceholderTime(t *testing.T) {
	s := newTestStore(t)
	arrived := time.Date(2026, 12, 5, 22, 6, 0, 0, time.UTC)
	later := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	if err := s.StoreChat("1@lid", "x", arrived); err != nil {
		t.Fatal(err)
	}
	s.StorePlaceholder("P", "1@lid", "1", "[unsupported message: placeholderMessage]", arrived, false)
	if got := s.placeholderTime("P", "1@lid", later); !got.Equal(arrived) {
		t.Errorf("placeholder time = %v, want %v", got, arrived)
	}
	if got := s.placeholderTime("none", "1@lid", later); !got.Equal(later) {
		t.Errorf("no placeholder: %v, want %v", got, later)
	}
	s.StoreMessage("R", "1@lid", "1", "real", arrived, false, "", "", "", nil, nil, nil, 0, "")
	if got := s.placeholderTime("R", "1@lid", later); !got.Equal(later) {
		t.Errorf("a real message's time is not a placeholder's: %v", got)
	}
}
