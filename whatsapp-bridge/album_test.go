package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// albumFixture makes n image files in the media folder and an albumSender that
// records what it sends instead of sending it, storing it as a real send does.
func albumFixture(t *testing.T, n int) (*MessageStore, []string, *albumSender, *[]*waProto.Message) {
	t.Helper()
	oldMedia, oldSpool := mediaDir, spoolDir
	mediaDir, spoolDir = t.TempDir(), ""
	t.Cleanup(func() { mediaDir, spoolDir = oldMedia, oldSpool })
	var paths []string
	for i := range n {
		p := filepath.Join(mediaDir, fmt.Sprintf("%d.JPG", i))
		if err := os.WriteFile(p, []byte{byte(i)}, 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	s := newTestStore(t)
	a := clientAlbumSender(newTestClient(t), s)
	sent := &[]*waProto.Message{}
	a.upload = func(_ context.Context, data []byte) (whatsmeow.UploadResponse, error) {
		return whatsmeow.UploadResponse{URL: fmt.Sprintf("https://mmg.whatsapp.net/%d", data[0]), MediaKey: []byte{1}, FileLength: 1}, nil
	}
	a.send = func(_ context.Context, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
		*sent = append(*sent, msg)
		// As whatsmeow does, a phone number's chat is answered as its LID.
		if to == testContactPN {
			to = testContactLID
		}
		return whatsmeow.SendResponse{ID: fmt.Sprintf("ALB%d", len(*sent)-1), Chat: to, Timestamp: time.Now()}, nil
	}
	return s, paths, &a, sent
}

func TestSendAlbumLinksImagesToTheHeader(t *testing.T) {
	s, paths, a, sent := albumFixture(t, 3)
	files, err := checkAlbum(SendAlbumRequest{MediaPaths: paths})
	if err != nil {
		t.Fatal(err)
	}
	out := sendAlbum(context.Background(), *a, testContactPN, files, "free to collect")
	if !out.Success || out.MessageID != "ALB0" || !reflect.DeepEqual(out.MessageIDs, []string{"ALB1", "ALB2", "ALB3"}) {
		t.Fatalf("answer = %+v", out)
	}
	if len(*sent) != 4 || (*sent)[0].GetAlbumMessage().GetExpectedImageCount() != 3 {
		t.Fatalf("sent = %v", *sent)
	}
	for i, msg := range (*sent)[1:] {
		link := msg.GetMessageContextInfo().GetMessageAssociation()
		key := link.GetParentMessageKey()
		if link.GetAssociationType() != waE2E.MessageAssociation_MEDIA_ALBUM || key.GetID() != "ALB0" ||
			!key.GetFromMe() || key.GetRemoteJID() != testContactLID.String() {
			t.Errorf("image %d link = %v", i, link)
		}
		wantCaption := ""
		if i == 0 {
			wantCaption = "free to collect"
		}
		img := msg.GetImageMessage()
		if img.GetURL() != fmt.Sprintf("https://mmg.whatsapp.net/%d", i) || img.GetMimetype() != "image/jpeg" || img.GetCaption() != wantCaption {
			t.Errorf("image %d = %v", i, img)
		}
	}

	// The history shows it as it shows a received album.
	if got, ok := readMessage(t, s, "ALB0"); !ok || got.content != "[album: 3 photos]" || got.chat != testContactLID.String() {
		t.Errorf("stored header = %+v (%v)", got, ok)
	}
	if got, ok := readMessage(t, s, "ALB1"); !ok || got.content != "free to collect" || got.mediaType != "image" {
		t.Errorf("stored first image = %+v (%v)", got, ok)
	}
	if got, ok := readMessage(t, s, "ALB3"); !ok || got.content != "" || got.mediaType != "image" {
		t.Errorf("stored last image = %+v (%v)", got, ok)
	}
}

func TestSendAlbumFailures(t *testing.T) {
	_, paths, a, sent := albumFixture(t, 3)
	files, err := checkAlbum(SendAlbumRequest{MediaPaths: paths})
	if err != nil {
		t.Fatal(err)
	}

	// The third send (the second image) fails: say what did go out.
	send := a.send
	a.send = func(ctx context.Context, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
		if len(*sent) == 2 {
			return whatsmeow.SendResponse{}, errors.New("gone")
		}
		return send(ctx, to, msg)
	}
	out := sendAlbum(context.Background(), *a, testContactPN, files, "")
	if out.Success || !strings.Contains(out.Message, "1 of 3") || !reflect.DeepEqual(out.MessageIDs, []string{"ALB1"}) {
		t.Errorf("partial answer = %+v", out)
	}

	// A failed upload sends nothing, not even the header.
	*sent = nil
	upload := a.upload
	a.upload = func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
		if data[0] == 2 {
			return whatsmeow.UploadResponse{}, errors.New("no")
		}
		return upload(ctx, data)
	}
	if out := sendAlbum(context.Background(), *a, testContactPN, files, ""); out.Success || len(*sent) != 0 {
		t.Errorf("failed upload: %+v, sent %d", out, len(*sent))
	}
}

func TestAlbumEndpointRefusesBadRequests(t *testing.T) {
	s, paths, _, _ := albumFixture(t, 2)
	pdf := filepath.Join(mediaDir, "a.pdf")
	outside := filepath.Join(t.TempDir(), "b.jpg")
	for _, p := range []string{pdf, outside} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	registerAlbumHandler(mux, newTestClient(t), s)
	for name, c := range map[string]struct {
		recipient string
		paths     []string
		status    int
		word      string
	}{
		"no recipient":  {"", paths, 400, "Recipient"},
		"one image":     {"123", paths[:1], 400, "2 to 30"},
		"too many":      {"123", strings.Split(strings.Repeat(paths[0]+"|", 30)+paths[0], "|"), 400, "2 to 30"},
		"document":      {"123", []string{paths[0], pdf}, 400, "image 2"},
		"outside":       {"123", []string{outside, paths[0]}, 400, "image 1"},
		"not connected": {"123", paths, 500, "Not connected"},
	} {
		body := fmt.Sprintf(`{"recipient": %q, "media_paths": ["%s"]}`, c.recipient, strings.Join(c.paths, `","`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/album", strings.NewReader(body)))
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.word) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
