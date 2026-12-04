package main

import (
	"encoding/json"
	"strings"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

// An embedded quote is a snapshot supplied with the reply. Keep the fields
// needed for display, without copying the nested message or media credentials.
type quotedMetadata struct {
	ChatJID        string `json:"chat_jid,omitempty"`
	ParticipantJID string `json:"participant_jid,omitempty"`
	Content        string `json:"content,omitempty"`
	MediaType      string `json:"media_type,omitempty"`
	Thumbnail      []byte `json:"thumbnail_base64,omitempty"`
}

func (quote quotedMetadata) sqlValue() any {
	if quote.ChatJID == "" && quote.ParticipantJID == "" && quote.Content == "" &&
		quote.MediaType == "" && len(quote.Thumbnail) == 0 {
		return nil
	}
	// This struct contains only strings and bytes, all JSON-serializable.
	data, _ := json.Marshal(quote)
	return string(data)
}

func quoteJID(value string) string {
	if strings.Count(value, "@") != 1 {
		return ""
	}
	jid, err := types.ParseJID(value)
	if err != nil || jid.User == "" || jid.Server == "" {
		return ""
	}
	return jid.ToNonAD().String()
}

func messageTextOrCaption(msg *waProto.Message) string {
	if text := extractTextContent(msg); text != "" {
		return text
	}
	return mediaCaption(msg)
}

func (meta *MessageMeta) setContext(msg *waProto.Message) {
	ctx := messageContextInfo(msg)
	if ctx == nil {
		return
	}
	meta.MentionedJIDs = ctx.GetMentionedJID()
	meta.QuotedMessageID = ctx.GetStanzaID()
	meta.IsForwarded = ctx.GetIsForwarded()
	if meta.QuotedMessageID == "" {
		return
	}

	quoted := ctx.GetQuotedMessage()
	if document := quoted.GetDocumentWithCaptionMessage().GetMessage(); document != nil {
		quoted = document
	}
	quote := quotedMetadata{
		ChatJID:        quoteJID(ctx.GetRemoteJID()),
		ParticipantJID: quoteJID(ctx.GetParticipant()),
		Content:        messageTextOrCaption(quoted),
	}
	var thumbnail []byte
	switch {
	case quoted.GetImageMessage() != nil:
		quote.MediaType = "image"
		thumbnail = quoted.GetImageMessage().GetJPEGThumbnail()
	case quoted.GetVideoMessage() != nil:
		quote.MediaType = "video"
		thumbnail = quoted.GetVideoMessage().GetJPEGThumbnail()
	case quoted.GetDocumentMessage() != nil:
		quote.MediaType = "document"
		thumbnail = quoted.GetDocumentMessage().GetJPEGThumbnail()
	case quoted.GetAudioMessage() != nil:
		quote.MediaType = "audio"
	case quoted.GetStickerMessage() != nil:
		quote.MediaType = "sticker"
	}
	// The embedded JPEG may be absent. Bound what we persist and return.
	if len(thumbnail) <= 32*1024 {
		quote.Thumbnail = thumbnail
	}
	meta.QuotedMetadata = quote
}
