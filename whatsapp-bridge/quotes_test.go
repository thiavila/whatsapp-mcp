package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestStoreQuotedReplies(t *testing.T) {
	dir := os.Getenv("WHATSAPP_TEST_QUOTED_STORE")
	if dir == "" {
		dir = t.TempDir()
	}
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	t.Setenv("WHATSAPP_EAGER_MEDIA_DOWNLOAD", "false")

	chat := types.NewJID("10001", types.HiddenUserServer)
	other := types.NewJID("10002", types.DefaultUserServer)
	ts := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	receive := func(jid types.JID, id string, offset int, msg *waProto.Message) {
		info := types.MessageInfo{
			MessageSource: types.MessageSource{Chat: jid, Sender: jid},
			ID:            id,
			Timestamp:     ts.Add(time.Duration(offset) * time.Minute),
		}
		handleMessage(nil, store, &events.Message{Info: info, Message: msg}, waLog.Noop)
	}
	text := func(s string) *waProto.Message { return &waProto.Message{Conversation: proto.String(s)} }
	reply := func(s string, ctx *waProto.ContextInfo) *waProto.Message {
		return &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String(s), ContextInfo: ctx,
		}}
	}

	var thumb bytes.Buffer
	if err := jpeg.Encode(&thumb, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	snapshot := &waProto.Message{ImageMessage: &waProto.ImageMessage{
		Caption: proto.String("Synthetic preview caption"), JPEGThumbnail: thumb.Bytes(),
		MediaKey: []byte("synthetic-key-must-not-be-copied"),
	}}
	receive(chat, "live-reply", 3, reply("Synthetic live reply", &waProto.ContextInfo{
		StanzaID: proto.String("original"), Participant: proto.String("10001:3@lid"), QuotedMessage: snapshot,
	}))
	receive(chat, "neighbor", 2, text("Independent neighbor"))
	receive(chat, "original", 0, &waProto.Message{ImageMessage: &waProto.ImageMessage{
		Caption: proto.String("Synthetic original caption"), DirectPath: proto.String("/v/synthetic.enc?key=keep"),
	}})
	// A sparse replay must retain previously observed quote details.
	receive(chat, "live-reply", 3, reply("Synthetic live reply", &waProto.ContextInfo{
		StanzaID: proto.String("original"),
	}))
	receive(chat, "missing-reply", 4, reply("Synthetic missing original", &waProto.ContextInfo{
		StanzaID: proto.String("missing"), QuotedMessage: snapshot,
	}))
	receive(other, "missing", 1, text("Same ID, unrelated chat"))
	receive(chat, "legacy-reply", 5, reply("Synthetic legacy reply", &waProto.ContextInfo{
		StanzaID: proto.String("original"),
	}))
	receive(chat, "changed-reply", 6, reply("Synthetic replaced quote", &waProto.ContextInfo{
		StanzaID: proto.String("original"), QuotedMessage: snapshot,
	}))
	receive(chat, "changed-reply", 6, reply("Synthetic replaced quote", &waProto.ContextInfo{
		StanzaID: proto.String("other-original"),
	}))
	receive(chat, "changed-reply", 6, text("Synthetic replaced quote"))

	history := histMsg("history-reply", uint64(ts.Add(7*time.Minute).Unix()), false, "", "",
		reply("Synthetic history reply", &waProto.ContextInfo{
			StanzaID: proto.String("original"), RemoteJID: proto.String("20001@s.whatsapp.net"),
			Participant: proto.String("10001:3@lid"), QuotedMessage: snapshot,
		}))
	handleHistorySync(nil, store, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{history},
		}},
	}}, waLog.Noop)

	receive(chat, "alias-guard-reply", 8, reply("Synthetic reply to another identity", &waProto.ContextInfo{
		StanzaID: proto.String("original"), RemoteJID: proto.String("10001@s.whatsapp.net"),
	}))

	for _, id := range []string{"live-reply", "history-reply", "missing-reply"} {
		var data string
		err := store.db.QueryRow("SELECT quoted_metadata FROM messages WHERE id = ? AND chat_jid = ?", id, chat.String()).Scan(&data)
		if err != nil || strings.Contains(data, "media_key") {
			t.Fatalf("%s: quote metadata: %s, %v", id, data, err)
		}
		var quote quotedMetadata
		if err := json.Unmarshal([]byte(data), &quote); err != nil ||
			quote.Content != "Synthetic preview caption" || !bytes.Equal(quote.Thumbnail, thumb.Bytes()) {
			t.Fatalf("%s: unexpected preview %+v, %v", id, quote, err)
		}
	}
	var changedID string
	var changedMetadata *string
	err = store.db.QueryRow("SELECT quoted_message_id, quoted_metadata FROM messages WHERE id = 'changed-reply'").
		Scan(&changedID, &changedMetadata)
	if err != nil || changedID != "other-original" || changedMetadata != nil {
		t.Fatalf("quote replacement: %q, %v, %v", changedID, changedMetadata, err)
	}

	_, filename, locator, _, _, _, _, err := store.GetMediaInfo("original", chat.String())
	if err != nil {
		t.Fatal(err)
	}
	if locator != "/v/synthetic.enc?key=keep" || extractDirectPathFromURL(locator) != locator {
		t.Fatalf("direct path was lost: %q", locator)
	}
	cacheDir := chatMediaDirectory(dir, chat.String())
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cacheDir, filename)
	var fullImage bytes.Buffer
	if err := jpeg.Encode(&fullImage, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, fullImage.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/api/download",
		strings.NewReader(`{"message_id":"original","chat_jid":"10001@lid"}`))
	res := httptest.NewRecorder()
	newRESTHandler(nil, store, BridgeConfig{}).ServeHTTP(res, req)
	var downloaded DownloadMediaResponse
	if err := json.Unmarshal(res.Body.Bytes(), &downloaded); err != nil ||
		res.Code != http.StatusOK || !downloaded.Success || downloaded.Path != path {
		t.Fatalf("download: HTTP %d, %s, %v", res.Code, res.Body.String(), err)
	}
}
