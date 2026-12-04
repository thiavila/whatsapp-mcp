package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
	IsRead    bool
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
	// dir holds messages.db and the per-chat media cache (BR-2).
	dir string
}

const (
	defaultEagerMediaMaxBytes      uint64 = 64 << 20
	defaultEagerMediaCacheMaxBytes uint64 = 2 << 30
	defaultMediaDownloadMaxBytes   uint64 = 512 << 20
	mediaEncryptionOverheadLimit   uint64 = 64 << 10
)

var eagerMediaDownloadSlots = make(chan struct{}, 2)

var eagerMediaCacheReservations mediaCacheReservations

// Chat represents a chat with basic information
type Chat struct {
	JID             string
	LastMessageTime time.Time
	// UnreadCount is signed because WhatsApp Web uses -1 as a sentinel
	// for "marked unread by user, count unknown".
	UnreadCount int32
}

// sqliteDSN builds a go-sqlite3 DSN for a database file inside dir. The path is
// made absolute and percent-escaped so that '%', '?' and '#' in a store
// directory stay part of the file name instead of being read as URI syntax
// (otherwise "sales%31" and "sales1" would open the same database).
//
// Both databases are written by the bridge while the MCP server reads them, so
// they run in WAL mode (readers never block the writer) with a busy timeout
// (a locked database waits instead of failing at once). Transactions take the
// write lock up front (_txlock=immediate) so a read-then-write transaction is
// never refused mid-way with SQLITE_BUSY, which the busy timeout cannot retry.
// go-sqlite3 defaults to synchronous=NORMAL, which in WAL mode skips the sync
// on commit; FULL keeps every committed Signal session update across a power
// loss or OS crash.
func sqliteDSN(dir, name string) string {
	path := filepath.Join(dir, name)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	return u.String() + "?_foreign_keys=on&_busy_timeout=10000&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate"
}

// Initialize message store in dir (the historical default is "store").
func NewMessageStore(dir string) (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", sqliteDSN(dir, "messages.db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP,
			unread_count INTEGER DEFAULT 0
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			is_read BOOLEAN DEFAULT FALSE,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Lightweight migration: ALTER TABLE ADD COLUMN errors out when the
	// column already exists, so probe with PRAGMA table_info and only ALTER
	// when missing. DBs created by older bridges (pre-unread, pre-BR-4
	// metadata) upgrade in place on first run; see migrateMessageSchema.
	if err := migrateMessageSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to migrate schema: %v", err)
	}

	store := &MessageStore{db: db, dir: dir}
	if err := migrateLabelTables(store); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to migrate label tables: %v", err)
	}
	return store, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time, unreadCount int32) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time, unread_count) VALUES (?, ?, ?, ?)",
		jid, name, lastMessageTime, unreadCount,
	)
	// Log the unread count update
	fmt.Printf("StoreChat: Updating chat %s with unread count: %d\n", jid, unreadCount)
	return err
}

// StoreHistoryChat upserts a chat seen in a history-sync chunk. Chunks arrive in
// any order, so last_message_time never moves backwards (compared as instants via
// julianday, since stored values may carry different UTC offsets), a known name is
// never blanked, and unread_count only changes when the chunk carries a count and is
// not older than what is stored (nil = the chunk did not say).
func (store *MessageStore) StoreHistoryChat(jid, name string, lastMessageTime time.Time, unreadCount *int32) error {
	var unread any
	if unreadCount != nil {
		unread = *unreadCount
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, name, last_message_time, unread_count) VALUES (?1, ?2, ?3, COALESCE(?4, 0))
		ON CONFLICT (jid) DO UPDATE SET
			name = COALESCE(NULLIF(excluded.name, ''), chats.name),
			unread_count = CASE
				WHEN ?4 IS NOT NULL AND (chats.last_message_time IS NULL
					OR julianday(chats.last_message_time) <= julianday(excluded.last_message_time))
				THEN ?4 ELSE chats.unread_count END,
			last_message_time = CASE
				WHEN chats.last_message_time IS NULL
					OR julianday(chats.last_message_time) < julianday(excluded.last_message_time)
				THEN excluded.last_message_time ELSE chats.last_message_time END`,
		jid, name, lastMessageTime, unread,
	)
	return err
}

// Store a message in the database.
//
// Re-storing an existing (id, chat_jid) refreshes the legacy columns like the
// old INSERT OR REPLACE did, but it never erases metadata already known
// (sender_jid, push_name, ...), never clears edited_at/revoked_at and never
// replaces the original content of a message that has been edited (BR-5).
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, meta MessageMeta) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(
		`INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, is_read,
		 sender_jid, sender_alt_jid, push_name, mentioned_jids, quoted_message_id, is_forwarded, quoted_metadata)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			content = CASE
				WHEN messages.edited_at IS NOT NULL THEN messages.content
				WHEN excluded.content = '' AND excluded.media_type <> '' THEN messages.content
				ELSE excluded.content END,
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me,
			media_type = excluded.media_type,
			filename = excluded.filename,
			url = excluded.url,
			media_key = excluded.media_key,
			file_sha256 = excluded.file_sha256,
			file_enc_sha256 = excluded.file_enc_sha256,
			file_length = excluded.file_length,
			is_read = excluded.is_read,
			sender_jid = COALESCE(excluded.sender_jid, messages.sender_jid),
			sender_alt_jid = COALESCE(excluded.sender_alt_jid, messages.sender_alt_jid),
			push_name = COALESCE(excluded.push_name, messages.push_name),
			mentioned_jids = COALESCE(excluded.mentioned_jids, messages.mentioned_jids),
			quoted_message_id = COALESCE(excluded.quoted_message_id, messages.quoted_message_id),
			quoted_metadata = CASE
				WHEN excluded.quoted_message_id IS NULL THEN messages.quoted_metadata
				WHEN excluded.quoted_message_id IS NOT messages.quoted_message_id THEN excluded.quoted_metadata
				WHEN excluded.quoted_metadata IS NULL OR messages.quoted_metadata IS NULL
					THEN COALESCE(excluded.quoted_metadata, messages.quoted_metadata)
				WHEN json_extract(excluded.quoted_metadata, '$.chat_jid') <>
				     json_extract(messages.quoted_metadata, '$.chat_jid')
				  OR json_extract(excluded.quoted_metadata, '$.participant_jid') <>
				     json_extract(messages.quoted_metadata, '$.participant_jid')
					THEN excluded.quoted_metadata
				ELSE json_patch(messages.quoted_metadata, excluded.quoted_metadata) END,
			is_forwarded = MAX(COALESCE(excluded.is_forwarded, 0), COALESCE(messages.is_forwarded, 0))`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, false,
		nullableString(meta.SenderJID), nullableString(meta.SenderAltJID), nullableString(meta.PushName),
		meta.mentionedJSON(), nullableString(meta.QuotedMessageID), meta.IsForwarded, meta.QuotedMetadata.sqlValue(),
	)
	if err != nil {
		return err
	}
	// Edits/revocations can arrive before their target (BR-5).
	if err := reconcilePendingEvents(tx, id, chatJID); err != nil {
		return err
	}
	return tx.Commit()
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename, is_read FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename, &msg.IsRead)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() ([]Chat, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time, unread_count FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []Chat
	for rows.Next() {
		var chat Chat
		err := rows.Scan(&chat.JID, &chat.LastMessageTime, &chat.UnreadCount)
		if err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}

	return chats, nil
}

// Get unread count for a chat
func (store *MessageStore) GetUnreadCount(chatJID string) (int32, error) {
	var unreadCount int32
	err := store.db.QueryRow("SELECT unread_count FROM chats WHERE jid = ?", chatJID).Scan(&unreadCount)
	if err != nil {
		return 0, err
	}
	return unreadCount, nil
}

// Mark chat as read
func (store *MessageStore) MarkChatAsRead(chatJID string) error {
	_, err := store.db.Exec("UPDATE chats SET unread_count = 0 WHERE jid = ?", chatJID)
	fmt.Printf("MarkChatAsRead: Marking chat %s as read\n", chatJID)
	return err
}

// Mark chat as unread
func (store *MessageStore) MarkChatAsUnread(chatJID string) error {
	// Use -1 as a sentinel for "user marked unread, real count unknown"
	// — matches the convention used by WhatsApp Web. Real counts (from the
	// receipt/history sync paths) overwrite this with the actual value.
	_, err := store.db.Exec("UPDATE chats SET unread_count = -1 WHERE jid = ?", chatJID)
	fmt.Printf("MarkChatAsUnread: Marking chat %s as unread\n", chatJID)
	return err
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// For now, we're ignoring non-text messages
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	// MessageID and Timestamp come from the WhatsApp server acknowledgement
	// (BR-7). They are the evidence that the message was sent and let
	// callers deduplicate retries.
	MessageID string `json:"message_id,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient        string `json:"recipient"`
	Message          string `json:"message"`
	MediaPath        string `json:"media_path,omitempty"`
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
	ReplyToSender    string `json:"-"`
	ReplyToMediaType string `json:"-"`
	ReplyToContent   string `json:"-"`
}

type ReplyContext struct {
	Sender    string
	Content   string
	MediaType string
	Filename  string
}

func parseRecipientJID(recipient string) (types.JID, error) {
	if strings.Contains(recipient, "@") {
		jid, err := types.ParseJID(recipient)
		if err != nil {
			return types.EmptyJID, err
		}
		return jid.ToNonAD(), nil
	}
	return types.NewJID(recipient, types.DefaultUserServer), nil
}

func replyChatCandidates(client *whatsmeow.Client, recipient types.JID) []string {
	candidates := []string{recipient.String()}
	ctx := context.Background()
	switch recipient.Server {
	case types.DefaultUserServer:
		if lid, err := client.Store.LIDs.GetLIDForPN(ctx, recipient); err == nil && !lid.IsEmpty() {
			candidates = append(candidates, lid.ToNonAD().String())
		}
	case types.HiddenUserServer:
		if pn, err := client.Store.LIDs.GetPNForLID(ctx, recipient); err == nil && !pn.IsEmpty() {
			candidates = append(candidates, pn.ToNonAD().String())
		}
	}
	return candidates
}

func (store *MessageStore) GetReplyContext(messageID, chatJID string) (ReplyContext, error) {
	var reply ReplyContext
	// Prefer the full sender JID (BR-4) over the legacy user-part column.
	err := store.db.QueryRow(
		"SELECT COALESCE(NULLIF(sender_jid, ''), sender), content, media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
		messageID,
		chatJID,
	).Scan(&reply.Sender, &reply.Content, &reply.MediaType, &reply.Filename)
	return reply, err
}

func resolveStoredSenderJID(client *whatsmeow.Client, sender string) (string, error) {
	if strings.Contains(sender, "@") {
		jid, err := types.ParseJID(sender)
		if err != nil {
			return "", err
		}
		return jid.ToNonAD().String(), nil
	}

	// Historical rows store only the user part. Prefer LID when the device store
	// knows that mapping; otherwise fall back to a regular phone-number JID.
	lid := types.NewJID(sender, types.HiddenUserServer)
	if pn, err := client.Store.LIDs.GetPNForLID(context.Background(), lid); err == nil && !pn.IsEmpty() {
		return lid.String(), nil
	}
	return types.NewJID(sender, types.DefaultUserServer).String(), nil
}

func buildOutgoingMessage(req SendMessageRequest) *waProto.Message {
	if req.ReplyToMessageID == "" {
		return &waProto.Message{Conversation: proto.String(req.Message)}
	}

	quoted := &waProto.Message{}
	switch req.ReplyToMediaType {
	case "image":
		quoted.ImageMessage = &waProto.ImageMessage{Mimetype: proto.String("image/jpeg")}
	case "video":
		quoted.VideoMessage = &waProto.VideoMessage{Mimetype: proto.String("video/mp4")}
	case "audio":
		quoted.AudioMessage = &waProto.AudioMessage{Mimetype: proto.String("audio/ogg; codecs=opus")}
	case "document":
		quoted.DocumentMessage = &waProto.DocumentMessage{Title: proto.String(req.ReplyToContent)}
	default:
		quoted.Conversation = proto.String(req.ReplyToContent)
	}

	return &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String(req.Message),
			ContextInfo: &waProto.ContextInfo{
				StanzaID:      proto.String(req.ReplyToMessageID),
				Participant:   proto.String(req.ReplyToSender),
				QuotedMessage: quoted,
				RemoteJID:     proto.String(req.Recipient),
			},
		},
	}
}

// sendResultResponse converts the outcome of a send into the REST payload.
func sendResultResponse(success bool, message string, resp whatsmeow.SendResponse) SendMessageResponse {
	out := SendMessageResponse{Success: success, Message: message}
	if success {
		out.MessageID = resp.ID
		if !resp.Timestamp.IsZero() {
			out.Timestamp = resp.Timestamp.Format(time.RFC3339)
		}
	}
	return out
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, req SendMessageRequest) (bool, string, whatsmeow.SendResponse) {
	var noResp whatsmeow.SendResponse
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp", noResp
	}
	recipient := req.Recipient
	message := req.Message
	mediaPath := req.MediaPath

	recipientJID, err := parseRecipientJID(recipient)
	if err != nil {
		return false, fmt.Sprintf("Error parsing JID: %v", err), noResp
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err), noResp
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			// Clients decide whether a document can be previewed from its mime type:
			// application/octet-stream renders as an unopenable blob, so derive the
			// real type from the extension and only fall back when it is unknown.
			mimeType = mime.TypeByExtension("." + fileExt)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err), noResp
		}

		fmt.Println("Media uploaded", resp)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err), noResp
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			// FileName is what clients display and use to name the saved file;
			// without it the document shows up as "untitled".
			fileName := filepath.Base(mediaPath)
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(fileName),
				FileName:      proto.String(fileName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg = buildOutgoingMessage(req)
	}

	// Send message
	resp, err := client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err), noResp
	}

	return true, fmt.Sprintf("Message sent to %s", recipient), resp
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			cmp.Or(img.GetDirectPath(), img.GetURL()), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			cmp.Or(vid.GetDirectPath(), vid.GetURL()), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			cmp.Or(aud.GetDirectPath(), aud.GetURL()), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			cmp.Or(doc.GetDirectPath(), doc.GetURL()), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

func eagerMediaDownloadEnabled() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("WHATSAPP_EAGER_MEDIA_DOWNLOAD")))
	return err == nil && enabled
}

func eagerMediaMaxBytes() uint64 {
	raw := strings.TrimSpace(os.Getenv("WHATSAPP_EAGER_MEDIA_MAX_BYTES"))
	if raw == "" {
		return defaultEagerMediaMaxBytes
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || value == 0 {
		return defaultEagerMediaMaxBytes
	}
	return value
}

func eagerMediaCacheMaxBytes() uint64 {
	raw := strings.TrimSpace(os.Getenv("WHATSAPP_EAGER_MEDIA_CACHE_MAX_BYTES"))
	if raw == "" {
		return defaultEagerMediaCacheMaxBytes
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || value == 0 {
		return defaultEagerMediaCacheMaxBytes
	}
	return value
}

func mediaDownloadMaxBytes() uint64 {
	raw := strings.TrimSpace(os.Getenv("WHATSAPP_MEDIA_DOWNLOAD_MAX_BYTES"))
	if raw == "" {
		return defaultMediaDownloadMaxBytes
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || value == 0 {
		return defaultMediaDownloadMaxBytes
	}
	return value
}

func mediaCacheHasCapacity(root string, incomingBytes, maxBytes uint64) (bool, error) {
	if incomingBytes > maxBytes {
		return false, nil
	}

	root = filepath.Clean(root)
	var usedBytes uint64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Dir(path) == root || !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		usedBytes += uint64(info.Size())
		return nil
	})
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return usedBytes <= maxBytes-incomingBytes, nil
}

type mediaCacheReservations struct {
	mu    sync.Mutex
	bytes uint64
}

func (reservations *mediaCacheReservations) reserve(
	root string,
	incomingBytes uint64,
	maxBytes uint64,
) (release func(), ok bool, err error) {
	reservations.mu.Lock()
	defer reservations.mu.Unlock()

	if incomingBytes > maxBytes || reservations.bytes > maxBytes-incomingBytes {
		return func() {}, false, nil
	}
	reservedAndIncoming := reservations.bytes + incomingBytes
	hasCapacity, err := mediaCacheHasCapacity(root, reservedAndIncoming, maxBytes)
	if err != nil || !hasCapacity {
		return func() {}, false, err
	}
	reservations.bytes = reservedAndIncoming

	var once sync.Once
	return func() {
		once.Do(func() {
			reservations.mu.Lock()
			reservations.bytes -= incomingBytes
			reservations.mu.Unlock()
		})
	}, true, nil
}

func sanitizeMediaFilename(filename string) string {
	base := filepath.Base(strings.ReplaceAll(filename, "\\", "/"))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "media"
	}
	return base
}

func uniqueMediaFilename(messageID, filename string) string {
	return sanitizeMediaFilename(messageID) + "-" + sanitizeMediaFilename(filename)
}

func chatMediaDirectory(root, chatJID string) string {
	name := sanitizeMediaFilename(strings.ReplaceAll(chatJID, ":", "_"))
	return filepath.Join(root, name)
}

func scheduleEagerMediaDownload(
	enabled bool,
	mediaType string,
	fileLength uint64,
	maxBytes uint64,
	slots chan struct{},
	download func() error,
	onError func(error),
) bool {
	if !enabled || mediaType == "" || fileLength == 0 || fileLength > maxBytes || download == nil {
		return false
	}

	select {
	case slots <- struct{}{}:
	default:
		return false
	}

	go func() {
		defer func() { <-slots }()
		if err := download(); err != nil && onError != nil {
			onError(err)
		}
	}()
	return true
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	messageID := msg.Info.ID
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Determine unread count
	var unreadCount int32 = 0
	if !msg.Info.IsFromMe {
		// If message is not from me, increment unread count
		currUnread, err := messageStore.GetUnreadCount(chatJID)
		if err == nil {
			unreadCount = currUnread + 1
		} else {
			unreadCount = 1
		}
	}

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp, unreadCount)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Edits and revocations are logged as events and never overwrite the
	// original message content (BR-5).
	if event, ok := protocolMessageEvent(msg.Info, msg.Message); ok {
		event.AliasChatJIDs = chatAliases(client, event.ChatJID)
		if err := messageStore.RecordMessageEvent(event); err != nil {
			logger.Warnf("Failed to record %s of message %s: %v", event.Type, event.TargetMessageID, err)
		} else {
			fmt.Printf("[%s] %s of message %s in %s by %s\n",
				event.Timestamp.Format("2006-01-02 15:04:05"), event.Type, event.TargetMessageID, chatJID, event.SenderJID)
		}
		return
	}

	// Extract text content
	content := messageTextOrCaption(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)
	if mediaType != "" {
		filename = uniqueMediaFilename(messageID, filename)
	}

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		messageID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
		extractMessageMeta(msg.Info, msg.Message),
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s: %s] %s\n", timestamp, direction, sender, mediaType, filename, content)
		} else if content != "" {
			fmt.Printf("[%s] %s %s: %s\n", timestamp, direction, sender, content)
		}

		if !msg.Info.IsFromMe && mediaType != "" {
			eagerEnabled := eagerMediaDownloadEnabled()
			scheduled := scheduleEagerMediaDownload(
				eagerEnabled,
				mediaType,
				fileLength,
				eagerMediaMaxBytes(),
				eagerMediaDownloadSlots,
				func() error {
					release, reserved, err := eagerMediaCacheReservations.reserve(
						messageStore.dir,
						fileLength,
						eagerMediaCacheMaxBytes(),
					)
					if err != nil {
						return fmt.Errorf("reserve media cache capacity: %w", err)
					}
					if !reserved {
						return fmt.Errorf("media cache capacity exceeded")
					}
					defer release()
					success, _, _, _, err := downloadMedia(
						client,
						messageStore,
						messageID,
						chatJID,
						eagerMediaMaxBytes(),
					)
					if err != nil {
						return err
					}
					if !success {
						return fmt.Errorf("media download did not succeed")
					}
					return nil
				},
				func(err error) {
					logger.Warnf("Failed to cache %s media for message %s: %v", mediaType, messageID, err)
				},
			)
			if eagerEnabled && !scheduled {
				logger.Warnf(
					"Skipped eager %s media cache for message %s: size=%d or workers busy",
					mediaType,
					messageID,
					fileLength,
				)
			}
		}
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

var errMediaTooLarge = errors.New("media exceeds configured download limit")

type sizeLimitedFile struct {
	File     *os.File
	maxBytes int64
}

func (file *sizeLimitedFile) Read(p []byte) (int, error) {
	return file.File.Read(p)
}

func (file *sizeLimitedFile) Write(p []byte) (int, error) {
	offset, err := file.File.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if offset < 0 || int64(len(p)) > file.maxBytes-offset {
		return 0, errMediaTooLarge
	}
	return file.File.Write(p)
}

func (file *sizeLimitedFile) Seek(offset int64, whence int) (int64, error) {
	return file.File.Seek(offset, whence)
}

func (file *sizeLimitedFile) ReadAt(p []byte, offset int64) (int, error) {
	return file.File.ReadAt(p, offset)
}

func (file *sizeLimitedFile) WriteAt(p []byte, offset int64) (int, error) {
	if offset < 0 || int64(len(p)) > file.maxBytes-offset {
		return 0, errMediaTooLarge
	}
	return file.File.WriteAt(p, offset)
}

func (file *sizeLimitedFile) Truncate(size int64) error {
	if size < 0 || size > file.maxBytes {
		return errMediaTooLarge
	}
	return file.File.Truncate(size)
}

func (file *sizeLimitedFile) Stat() (os.FileInfo, error) {
	return file.File.Stat()
}

func downloadMediaToFile(
	ctx context.Context,
	client *whatsmeow.Client,
	downloader *MediaDownloader,
	path string,
	expectedBytes uint64,
	maxBytes uint64,
) (err error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".whatsapp-media-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() {
		_ = temporary.Close()
		if err != nil {
			_ = os.Remove(temporaryPath)
		}
	}()

	if err = temporary.Chmod(0o600); err != nil {
		return err
	}
	limitedBytes := maxBytes
	if limitedBytes <= ^uint64(0)-mediaEncryptionOverheadLimit {
		limitedBytes += mediaEncryptionOverheadLimit
	}
	maxInt64 := uint64(^uint64(0) >> 1)
	if limitedBytes > maxInt64 {
		limitedBytes = maxInt64
	}
	limited := &sizeLimitedFile{File: temporary, maxBytes: int64(limitedBytes)}
	if err = client.DownloadToFile(ctx, downloader, limited); err != nil {
		return err
	}
	info, err := temporary.Stat()
	if err != nil {
		return err
	}
	if info.Size() < 0 || uint64(info.Size()) != expectedBytes || uint64(info.Size()) > maxBytes {
		return fmt.Errorf(
			"downloaded media size %d does not match expected size %d: %w",
			info.Size(),
			expectedBytes,
			errMediaTooLarge,
		)
	}
	if err = temporary.Sync(); err != nil {
		return err
	}
	if err = temporary.Close(); err != nil {
		return err
	}
	if err = os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, maxBytes uint64) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := chatMediaDirectory(messageStore.dir, chatJID)
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}
	if err := os.Chmod(chatDir, 0o700); err != nil {
		return false, "", "", "", fmt.Errorf("failed to secure chat directory: %v", err)
	}

	// Generate a local path for the file
	filename = sanitizeMediaFilename(filename)
	localPath = filepath.Join(chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}
	if fileLength > maxBytes {
		return false, "", "", "", fmt.Errorf("declared media size %d exceeds limit %d: %w", fileLength, maxBytes, errMediaTooLarge)
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	// New rows can already carry a direct path in the legacy URL column.
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Stream through a bounded temporary file so sender-controlled metadata
	// cannot force an unbounded in-memory allocation. Rename only after
	// whatsmeow verifies the hashes and we verify the plaintext size.
	if err := downloadMediaToFile(
		context.Background(),
		client,
		downloader,
		localPath,
		fileLength,
		maxBytes,
	); err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, fileLength)
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	if strings.HasPrefix(url, "/") {
		return url
	}
	// The direct path includes WhatsApp's signed query parameters. Dropping
	// them makes DownloadMediaWithPath build an invalid CDN request (HTTP 403).
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/file.enc?ccb=11-4&oh=...
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}
	return "/" + parts[1]
}

// GetChatsResponse represents the response for the get chats API
type GetChatsResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
	Chats   []Chat `json:"chats,omitempty"`
}

// MarkChatReadRequest represents the request body for marking a chat as read/unread
type MarkChatReadRequest struct {
	ChatJID string `json:"chat_jid"`
	Read    bool   `json:"read"` // true to mark as read, false to mark as unread
}

// MarkChatReadResponse represents the response for marking a chat as read/unread
type MarkChatReadResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// HealthResponse is served by GET /api/health without a token. It carries no
// chat data: it only lets a supervisor tell which instance owns a port.
type HealthResponse struct {
	Success   bool   `json:"success"`
	Instance  string `json:"instance"`
	Connected bool   `json:"connected"`
	LoggedIn  bool   `json:"logged_in"`
	Auth      string `json:"auth"`
}

// newRESTHandler builds the full REST API (all routes plus the auth/host
// guards) on a private mux, so several bridge instances never share routes.
func newRESTHandler(client *whatsmeow.Client, messageStore *MessageStore, cfg BridgeConfig) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc(healthPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		resp := HealthResponse{Success: true, Instance: cfg.Instance, Auth: cfg.AuthMode}
		if client != nil {
			resp.Connected = client.IsConnected()
			resp.LoggedIn = client.IsLoggedIn()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	// Handler for sending messages
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		// Phone numbers go through the server lookup (see resolveRecipient): the JID
		// isn't always the digits as typed, e.g. Brazilian numbers without the 9.
		recipientJID, err := resolveRecipient(r.Context(), client.IsOnWhatsApp, req.Recipient)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(SendMessageResponse{Success: false, Message: err.Error()})
			return
		}
		req.Recipient = recipientJID.String()

		if req.ReplyToMessageID != "" {
			recipientJID, err := parseRecipientJID(req.Recipient)
			if err != nil {
				http.Error(w, "Invalid recipient", http.StatusBadRequest)
				return
			}

			var reply ReplyContext
			var matchedChatJID string
			for _, candidate := range replyChatCandidates(client, recipientJID) {
				reply, err = messageStore.GetReplyContext(req.ReplyToMessageID, candidate)
				if err == nil {
					matchedChatJID = candidate
					break
				}
				if !errors.Is(err, sql.ErrNoRows) {
					break
				}
			}
			if err != nil || matchedChatJID == "" {
				http.Error(w, "Quoted message not found in recipient chat", http.StatusBadRequest)
				return
			}
			senderJID, err := resolveStoredSenderJID(client, reply.Sender)
			if err != nil {
				http.Error(w, "Invalid quoted message sender", http.StatusBadRequest)
				return
			}
			req.Recipient = matchedChatJID
			req.ReplyToSender = senderJID
			req.ReplyToMediaType = reply.MediaType
			req.ReplyToContent = reply.Content
			if req.ReplyToContent == "" && reply.MediaType == "document" {
				req.ReplyToContent = reply.Filename
			}
		}

		fmt.Println("Received request to send message", req.Message, req.MediaPath)

		// Send the message
		success, message, sendResp := sendWhatsAppMessage(client, req)
		fmt.Println("Message sent", success, message, sendResp.ID)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response (BR-7: includes message_id and server timestamp)
		json.NewEncoder(w).Encode(sendResultResponse(success, message, sendResp))
	})

	// Handler for downloading media
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(
			client,
			messageStore,
			req.MessageID,
			req.ChatJID,
			mediaDownloadMaxBytes(),
		)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	// Handler for getting all chats with unread counts
	mux.HandleFunc("/api/chats", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Get all chats
		chats, err := messageStore.GetChats()

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle errors
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(GetChatsResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to get chats: %v", err),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(GetChatsResponse{
			Success: true,
			Chats:   chats,
		})
	})

	// Handler for marking a chat as read or unread
	mux.HandleFunc("/api/mark-read", func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req MarkChatReadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.ChatJID == "" {
			http.Error(w, "Chat JID is required", http.StatusBadRequest)
			return
		}

		var err error
		var actionMsg string

		// Mark chat as read or unread based on request
		if req.Read {
			err = messageStore.MarkChatAsRead(req.ChatJID)
			actionMsg = "Chat marked as read"
		} else {
			err = messageStore.MarkChatAsUnread(req.ChatJID)
			actionMsg = "Chat marked as unread"
		}

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle errors
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(MarkChatReadResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to update chat status: %v", err),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(MarkChatReadResponse{
			Success: true,
			Message: actionMsg,
		})
	})

	// Register routes from sibling files (labels.go, messaging.go, groups.go, contacts.go).
	registerLabelRoutes(mux, client, messageStore)
	registerMessagingRoutes(mux, client, messageStore)
	registerGroupRoutes(mux, client)
	registerContactRoutes(mux, client)

	return withAPIGuards(cfg, mux, func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	})
}

// startRESTServer binds the REST API to 127.0.0.1:<cfg.Port> (loopback only —
// never expose to LAN) and serves it in the background. Binding errors are
// returned instead of being printed and ignored, so a port clash between two
// instances fails loudly at startup.
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, cfg BridgeConfig) (*http.Server, net.Addr, error) {
	serverAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	listener, err := net.Listen("tcp", serverAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on %s: %w", serverAddr, err)
	}
	server := &http.Server{
		Handler:           newRESTHandler(client, messageStore, cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("Starting REST API server on %s (instance %s, auth %s)...\n", listener.Addr(), cfg.Instance, cfg.AuthMode)

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
	return server, listener.Addr(), nil
}

func main() {
	cfg, err := loadBridgeConfig(os.Args[1:], os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "whatsapp-bridge: configuration error: %v\n", err)
		os.Exit(2)
	}

	if cfg.CheckStore {
		if err := checkStoreCopy(cfg.StoreDir); err != nil {
			fmt.Fprintln(os.Stderr, "store canary failed:", err)
			os.Exit(1)
		}
		fmt.Println("STORE_CANARY_OK")
		return
	}

	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client (instance %s, store %s, port %d, auth %s)...",
		cfg.Instance, cfg.StoreDir, cfg.Port, cfg.AuthMode)
	if cfg.AuthMode == authModeOff {
		fmt.Println(authWarningBanner(cfg))
	} else if cfg.AuthMode == authModeWarn {
		logger.Warnf("REST auth in WARN mode: unauthenticated calls are logged but still served. Switch to enforce once every client sends the token.")
	}
	if cfg.Instance != defaultInstance {
		// Shown under "Linked devices" on the phone for new pairings, so each
		// agent number is easy to tell apart.
		store.DeviceProps.Os = proto.String("whatsapp-bridge " + cfg.Instance)
	}
	applyFullHistorySync(cfg)

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(cfg.StoreDir, 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", sqliteDSN(cfg.StoreDir, "whatsapp.db"), dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	// Without this, the full app-state sync done right after pairing emits no
	// events, so WhatsApp Business labels (and their chat/message associations)
	// were never stored; only later incremental changes reached the database.
	client.EmitAppStateEventsOnFullSync = true

	if cfg.Logout {
		if client.Store.ID == nil {
			fmt.Println("Not paired: nothing to log out.")
			return
		}
		if err := client.Connect(); err != nil {
			logger.Errorf("Failed to connect for logout: %v", err)
			os.Exit(1)
		}
		// Connect returns before authentication finishes; Logout needs a live session.
		deadline := time.Now().Add(30 * time.Second)
		for !client.IsLoggedIn() && time.Now().Before(deadline) {
			time.Sleep(500 * time.Millisecond)
		}
		if !client.IsLoggedIn() {
			logger.Errorf("Logout aborted: the session did not authenticate within 30s (nothing was deleted)")
			os.Exit(1)
		}
		if err := client.Logout(context.Background()); err != nil {
			logger.Errorf("Logout failed: %v", err)
			os.Exit(1)
		}
		fmt.Println("Logged out: the device was unlinked from the phone and the local session deleted.")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore(cfg.StoreDir)
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.MarkChatAsRead:
			// Handle chat read status changes from other devices
			fmt.Printf("MarkChatAsRead: %v\n", v)
			handleMarkChatAsRead(messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		case *events.Receipt:
			// Handle receipt events (when someone reads a message we sent)
			fmt.Printf("Received receipt: %v\n", v)
			handleReceipt(messageStore, v, logger)

		case *events.LabelEdit:
			handleLabelEdit(messageStore, v, logger)
		case *events.LabelAssociationChat:
			handleLabelAssociationChat(messageStore, v, logger)
		case *events.LabelAssociationMessage:
			handleLabelAssociationMessage(messageStore, v, logger)
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone
		for evt := range qrChan {
			if evt.Event == "code" {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				fmt.Printf("\n[QR_RAW]%s[/QR_RAW]\n", evt.Code)
			} else if evt.Event == "success" {
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// One-time label backfill for sessions paired before labels were captured.
	go backfillLabelsIfEmpty(client, messageStore, logger)

	// Start REST API server
	if _, _, err := startRESTServer(client, messageStore, cfg); err != nil {
		logger.Errorf("Failed to start REST API server: %v", err)
		client.Disconnect()
		os.Exit(1)
	}

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	if isDirectChat(jid) {
		var contacts contactGetter
		var lids lidMapper
		if client != nil && client.Store != nil {
			if client.Store.Contacts != nil {
				contacts = client.Store.Contacts
			}
			if client.Store.LIDs != nil {
				lids = client.Store.LIDs
			}
		}
		return resolveDirectChatName(context.Background(), messageStore, contacts, lids, jid)
	}

	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// Not a group nor a one-to-one chat (newsletter, broadcast, bot...)
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

// Handle history sync events

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

// Handle chat read status changes from other devices
func handleMarkChatAsRead(messageStore *MessageStore, evt *events.MarkChatAsRead, logger waLog.Logger) {
	// Full app-state syncs replay old read markers (now emitted because labels
	// need EmitAppStateEventsOnFullSync); applying them would overwrite the
	// unread state of newer messages. Only live changes are applied.
	if evt.FromFullSync {
		return
	}
	chatJID := evt.JID.String()

	// Check if we have an action and if the chat was marked as read
	if evt.Action != nil && evt.Action.Read != nil {
		if *evt.Action.Read {
			// Chat was marked as read, update the database
			err := messageStore.MarkChatAsRead(chatJID)
			if err != nil {
				logger.Warnf("Failed to update read status for chat %s: %v", chatJID, err)
			} else {
				logger.Infof("Chat %s marked as read from another device at %s",
					chatJID, evt.Timestamp.Format("2006-01-02 15:04:05"))
			}
		} else {
			// Chat was marked as unread, update the database
			err := messageStore.MarkChatAsUnread(chatJID)
			if err != nil {
				logger.Warnf("Failed to update unread status for chat %s: %v", chatJID, err)
			} else {
				logger.Infof("Chat %s marked as unread from another device at %s",
					chatJID, evt.Timestamp.Format("2006-01-02 15:04:05"))
			}
		}
	}
}

// Handle receipt events (e.g., when someone reads a message we sent)
func handleReceipt(messageStore *MessageStore, receipt *events.Receipt, logger waLog.Logger) {
	chatJID := receipt.Chat.String()
	// Print receipt details for debugging
	fmt.Printf("Receipt details: chat=%s, sender=%s, isFromMe=%v, messageIDs=%v\n",
		chatJID, receipt.Sender.User, receipt.IsFromMe, receipt.MessageIDs)

	logger.Infof("Received receipt for messages not in database - can't update read status for specific messages")
	// Although we don't have the specific messages, if this is a receipt we generated,
	// we can still update the chat's unread count
	if receipt.IsFromMe {
		err := messageStore.MarkChatAsRead(chatJID)
		if err != nil {
			logger.Warnf("Failed to mark chat %s as read: %v", chatJID, err)
		} else {
			fmt.Printf("Received receipt for our read action - marking chat %s as read\n", chatJID)
		}
	}

	// If the receipt is from us (we generated it), it means we've read messages in this chat
	if receipt.IsFromMe {
		// Check if any of the messages are incoming (sent to us)
		hasIncomingMessages, err := messageStore.AreMessagesIncoming(receipt.MessageIDs, chatJID)
		if err != nil {
			logger.Warnf("Failed to check if messages are incoming: %v", err)
		} else if hasIncomingMessages {
			// This is a receipt we generated for incoming messages
			// Mark the chat as read (set unread count to 0)
			err := messageStore.MarkChatAsRead(chatJID)
			if err != nil {
				logger.Warnf("Failed to mark chat %s as read: %v", chatJID, err)
			} else {
				fmt.Printf("We've read incoming messages in chat %s - marking chat as read\n", chatJID)
			}
		} else {
			fmt.Printf("We've read our own messages in chat %s - not changing unread count\n", chatJID)
		}
	} else {
		// This is a receipt from another user indicating they've read our messages
		fmt.Printf("User %s has read our messages in chat %s\n", receipt.Sender.User, chatJID)
	}
}

// Mark specific message as read
func (store *MessageStore) MarkMessageAsRead(messageID, chatJID string) error {
	_, err := store.db.Exec("UPDATE messages SET is_read = TRUE WHERE id = ? AND chat_jid = ?",
		messageID, chatJID)
	return err
}

// Check if messages are incoming (not from us)
func (store *MessageStore) AreMessagesIncoming(messageIDs []string, chatJID string) (bool, error) {
	// If no message IDs, return false
	if len(messageIDs) == 0 {
		return false, nil
	}

	// Prepare query to check if any of the messages are incoming (is_from_me = 0)
	query := `
		SELECT COUNT(*) 
		FROM messages 
		WHERE id IN (` + strings.Repeat("?,", len(messageIDs)-1) + `?) 
		AND chat_jid = ? 
		AND is_from_me = 0`

	// Prepare arguments for the query
	args := make([]interface{}, len(messageIDs)+1)
	for i, id := range messageIDs {
		args[i] = id
	}
	args[len(messageIDs)] = chatJID

	// Execute query
	var count int
	err := store.db.QueryRow(query, args...).Scan(&count)
	if err != nil {
		return false, err
	}

	// If count > 0, at least one message is incoming
	return count > 0, nil
}

// applyFullHistorySync configures the companion DeviceProps sent at pairing
// time so the phone uploads up to cfg.FullHistoryDays of history instead of
// only the recent window. Only new pairings are affected.
func applyFullHistorySync(cfg BridgeConfig) {
	if cfg.FullHistoryDays == 0 {
		return
	}
	store.DeviceProps.RequireFullSync = proto.Bool(true)
	if store.DeviceProps.HistorySyncConfig == nil {
		store.DeviceProps.HistorySyncConfig = &waCompanionReg.DeviceProps_HistorySyncConfig{}
	}
	store.DeviceProps.HistorySyncConfig.FullSyncDaysLimit = proto.Uint32(cfg.FullHistoryDays)
}
