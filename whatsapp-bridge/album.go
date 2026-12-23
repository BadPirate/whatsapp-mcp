package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// Albums: several images WhatsApp shows as one group.
//
// whatsmeow has no call for it, but it is only a convention between messages:
// a header (AlbumMessage) says how many images follow, and each image is a
// message of its own whose MessageAssociation names the header. The caption
// sits on the first image, as the phone app puts it.

const (
	minAlbumImages = 2
	maxAlbumImages = 30
)

// SendAlbumRequest is the body of POST /api/album.
type SendAlbumRequest struct {
	Recipient  string   `json:"recipient"`
	MediaPaths []string `json:"media_paths"`
	Caption    string   `json:"caption,omitempty"`
}

// SendAlbumResponse is its answer. MessageID is the album's header; MessageIDs
// are the images that were sent, in order, also when a later one failed.
type SendAlbumResponse struct {
	SendMessageResponse
	MessageIDs []string `json:"message_ids,omitempty"`
}

// albumSender is what sending an album needs from the WhatsApp client.
type albumSender struct {
	upload func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error)
	send   func(ctx context.Context, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error)
	key    func(chat types.JID, id types.MessageID) *waCommon.MessageKey
	// store saves a sent message; it returns a note when that failed.
	store func(to types.JID, msg *waProto.Message, resp whatsmeow.SendResponse) string
}

func clientAlbumSender(client *whatsmeow.Client, messageStore *MessageStore) albumSender {
	return albumSender{
		upload: func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
			return client.Upload(ctx, data, whatsmeow.MediaImage)
		},
		send: func(ctx context.Context, to types.JID, msg *waProto.Message) (whatsmeow.SendResponse, error) {
			return client.SendMessage(ctx, to, msg)
		},
		key: func(chat types.JID, id types.MessageID) *waCommon.MessageKey {
			return client.BuildMessageKey(chat, types.EmptyJID, id)
		},
		store: func(to types.JID, msg *waProto.Message, resp whatsmeow.SendResponse) string {
			return storeSentMessage(client, messageStore, to, msg, resp)
		},
	}
}

// albumFile is a checked image file.
type albumFile struct {
	path     string
	mimeType string
}

// checkAlbum resolves the request's files, all of them before any is uploaded.
func checkAlbum(req SendAlbumRequest) ([]albumFile, error) {
	if n := len(req.MediaPaths); n < minAlbumImages || n > maxAlbumImages {
		return nil, fmt.Errorf("an album takes %d to %d images, got %d", minAlbumImages, maxAlbumImages, n)
	}
	files := make([]albumFile, 0, len(req.MediaPaths))
	for i, p := range req.MediaPaths {
		path, err := allowedMediaPath(p)
		if err != nil {
			return nil, fmt.Errorf("image %d: media path rejected: %v", i+1, err)
		}
		mimeType := imageMimeTypes[strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))]
		if mimeType == "" {
			return nil, fmt.Errorf("image %d is not a JPEG, PNG, GIF or WebP file; an album takes only images", i+1)
		}
		files = append(files, albumFile{path, mimeType})
	}
	return files, nil
}

// sendAlbum uploads every image first, so that a bad file or a failed upload
// sends nothing, then sends the header and the images in order.
func sendAlbum(ctx context.Context, a albumSender, to types.JID, files []albumFile, caption string) SendAlbumResponse {
	var out SendAlbumResponse
	images := make([]*waProto.ImageMessage, 0, len(files))
	for i, f := range files {
		data, err := os.ReadFile(f.path)
		if err != nil {
			out.Message = fmt.Sprintf("Error reading image %d, nothing was sent: %v", i+1, err)
			return out
		}
		resp, err := a.upload(ctx, data)
		if err != nil {
			out.Message = fmt.Sprintf("Error uploading image %d, nothing was sent: %v", i+1, err)
			return out
		}
		images = append(images, newImageMessage(resp, f.mimeType, ""))
	}
	images[0].Caption = proto.String(caption)

	header := &waProto.Message{AlbumMessage: &waE2E.AlbumMessage{
		ExpectedImageCount: proto.Uint32(uint32(len(images))),
	}}
	sent, err := a.send(ctx, to, header)
	if err != nil {
		out.Message = fmt.Sprintf("Error sending the album: %v", err)
		return out
	}
	out.MessageID = sent.ID
	note := a.store(to, header, sent)

	// whatsmeow sends to a phone number under its LID: name the header by the
	// chat it really went to.
	chat := sent.Chat
	if chat.IsEmpty() {
		chat = to
	}
	for i, image := range images {
		msg := &waProto.Message{
			ImageMessage: image,
			MessageContextInfo: &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
				AssociationType:  waE2E.MessageAssociation_MEDIA_ALBUM.Enum(),
				ParentMessageKey: a.key(chat, sent.ID),
			}},
		}
		resp, err := a.send(ctx, to, msg)
		if err != nil {
			out.Message = fmt.Sprintf("Error sending image %d of the album: %v. %d of %d images were sent, so check the chat before retrying%s",
				i+1, err, i, len(images), note)
			return out
		}
		out.MessageIDs = append(out.MessageIDs, resp.ID)
		if n := a.store(to, msg, resp); n != "" {
			note = n
		}
	}
	out.Success = true
	out.Message = fmt.Sprintf("Album of %d images sent%s", len(images), note)
	return out
}

// registerAlbumHandler adds POST /api/album to the bridge API, behind the same
// token check as the other endpoints.
func registerAlbumHandler(mux *http.ServeMux, client *whatsmeow.Client, messageStore *MessageStore) {
	mux.HandleFunc("/api/album", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req SendAlbumRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}
		to, err := parseRecipient(req.Recipient)
		if err != nil {
			http.Error(w, fmt.Sprintf("Error parsing JID: %v", err), http.StatusBadRequest)
			return
		}
		files, err := checkAlbum(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		fmt.Printf("Received request to send an album of %d images\n", len(files))
		var out SendAlbumResponse
		if client.IsConnected() {
			// Not the request's context: a caller that hangs up must not cut
			// the album in half.
			out = sendAlbum(context.Background(), clientAlbumSender(client, messageStore), to, files, req.Caption)
		} else {
			out.Message = "Not connected to WhatsApp"
		}
		fmt.Println("Album sent", out.Success, out.Message)

		w.Header().Set("Content-Type", "application/json")
		if !out.Success {
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(out)
	})
}
