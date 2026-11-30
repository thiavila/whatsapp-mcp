package main

import (
	"context"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// contactGetter and lidMapper are the slices of whatsmeow's ContactStore and
// LIDStore that chat naming needs; injected so the logic is testable.
type contactGetter interface {
	GetContact(ctx context.Context, user types.JID) (types.ContactInfo, error)
}

type lidMapper interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

func isDirectChat(jid types.JID) bool {
	return jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer
}

// isPlaceholderChatName reports whether a stored chat name is only an
// identifier (a phone number or a LID) rather than a human name.
func isPlaceholderChatName(name string, jid types.JID) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == jid.User || name == jid.String() {
		return true
	}
	digits := strings.TrimPrefix(name, "+")
	return digits != "" && strings.Trim(digits, "0123456789") == ""
}

// directChatAliases returns the chat JID followed by its other identity (the
// phone-number JID of a LID, or the LID of a phone number) when it is known.
func directChatAliases(ctx context.Context, lids lidMapper, jid types.JID) []types.JID {
	jid = jid.ToNonAD()
	aliases := []types.JID{jid}
	if lids == nil {
		return aliases
	}
	var alt types.JID
	var err error
	switch jid.Server {
	case types.HiddenUserServer:
		alt, err = lids.GetPNForLID(ctx, jid)
	case types.DefaultUserServer:
		alt, err = lids.GetLIDForPN(ctx, jid)
	}
	if err == nil && !alt.IsEmpty() {
		aliases = append(aliases, alt.ToNonAD())
	}
	return aliases
}

// directChatName resolves the name of a one-to-one chat.
//
// WhatsApp now delivers most direct chats under the contact's LID, while the
// address-book name is stored under the phone-number JID (and the reverse can
// happen too), so both identities are consulted. The address-book name wins
// over the business name, the profile (push) name and the first name.
//
// When nothing is known it returns the JID user and false. It never falls back
// to the message sender: for an outgoing message that is our own id, which
// used to name every new chat after ourselves.
func directChatName(ctx context.Context, contacts contactGetter, lids lidMapper, jid types.JID) (string, bool) {
	var infos []types.ContactInfo
	if contacts != nil {
		for _, alias := range directChatAliases(ctx, lids, jid) {
			if info, err := contacts.GetContact(ctx, alias); err == nil && info.Found {
				infos = append(infos, info)
			}
		}
	}
	fields := []func(types.ContactInfo) string{
		func(i types.ContactInfo) string { return i.FullName },
		func(i types.ContactInfo) string { return i.BusinessName },
		func(i types.ContactInfo) string { return i.PushName },
		func(i types.ContactInfo) string { return i.FirstName },
	}
	for _, field := range fields {
		for _, info := range infos {
			if name := strings.TrimSpace(field(info)); name != "" {
				return name, true
			}
		}
	}
	return jid.User, false
}

// resolveDirectChatName picks the name to store for a one-to-one chat: the
// freshly resolved contact name, else a human name already stored, else the
// chat's JID user. A stored placeholder never sticks, so chats named after a
// bare identifier heal on their next message.
func resolveDirectChatName(ctx context.Context, messageStore *MessageStore, contacts contactGetter, lids lidMapper, jid types.JID) string {
	name, found := directChatName(ctx, contacts, lids, jid)
	if found {
		return name
	}
	var existing string
	if err := messageStore.db.QueryRow("SELECT COALESCE(name, '') FROM chats WHERE jid = ?", jid.String()).Scan(&existing); err == nil &&
		!isPlaceholderChatName(existing, jid) {
		return existing
	}
	return name
}
