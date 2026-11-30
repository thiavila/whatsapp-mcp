package main

import (
	"context"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

type fakeContacts map[types.JID]types.ContactInfo

func (f fakeContacts) GetContact(_ context.Context, user types.JID) (types.ContactInfo, error) {
	info, ok := f[user]
	info.Found = ok
	return info, nil
}

type fakeLIDs map[types.JID]types.JID // lid -> pn

func (f fakeLIDs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return f[lid], nil
}

func (f fakeLIDs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	for lid, mapped := range f {
		if mapped == pn {
			return lid, nil
		}
	}
	return types.EmptyJID, nil
}

var (
	chatLID = types.NewJID("139376151527560", types.HiddenUserServer)
	chatPN  = types.NewJID("5511900000001", types.DefaultUserServer)
)

func TestDirectChatNameUsesAddressBookNameStoredUnderPhoneJID(t *testing.T) {
	contacts := fakeContacts{
		chatPN:  {FullName: "Michel Sobrenome"},
		chatLID: {PushName: "Michel"},
	}
	lids := fakeLIDs{chatLID: chatPN}
	for _, jid := range []types.JID{chatLID, chatPN} {
		name, found := directChatName(context.Background(), contacts, lids, jid)
		if !found || name != "Michel Sobrenome" {
			t.Fatalf("%s: got %q found=%v, want the address-book name", jid, name, found)
		}
	}
}

func TestDirectChatNameFallsBackToPushNameThenJIDUser(t *testing.T) {
	lids := fakeLIDs{chatLID: chatPN}
	name, found := directChatName(context.Background(), fakeContacts{chatLID: {PushName: "Michel"}}, lids, chatLID)
	if !found || name != "Michel" {
		t.Fatalf("got %q found=%v, want push name", name, found)
	}
	name, found = directChatName(context.Background(), fakeContacts{}, lids, chatLID)
	if found || name != chatLID.User {
		t.Fatalf("got %q found=%v, want the JID user and not found", name, found)
	}
	name, found = directChatName(context.Background(), nil, nil, chatLID)
	if found || name != chatLID.User {
		t.Fatalf("nil stores: got %q found=%v", name, found)
	}
}

func TestIsPlaceholderChatName(t *testing.T) {
	for name, want := range map[string]bool{
		"":                 true,
		"185602716745983":  true,
		"+5511900000001":   true,
		chatLID.String():   true,
		"Michel Sobrenome": false,
		"8 Ball Shop":      false,
		"+":                false,
	} {
		if got := isPlaceholderChatName(name, chatLID); got != want {
			t.Errorf("isPlaceholderChatName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestGetChatNameHealsDirectChatNamedAfterOurOwnLID(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const ownLID = "185602716745983"
	if _, err := store.db.Exec("INSERT INTO chats (jid, name) VALUES (?, ?), (?, ?)",
		chatLID.String(), ownLID, chatPN.String(), "Nome Guardado"); err != nil {
		t.Fatal(err)
	}
	contacts := fakeContacts{chatPN: {FullName: "Michel Sobrenome"}}
	lids := fakeLIDs{chatLID: chatPN}

	// Stored placeholder is replaced by the resolved name, whoever sent the message.
	if got := resolveDirectChatName(context.Background(), store, contacts, lids, chatLID); got != "Michel Sobrenome" {
		t.Fatalf("got %q, want resolved name", got)
	}
	// Without a contact, a stored human name is kept and a placeholder becomes the JID user.
	if got := resolveDirectChatName(context.Background(), store, fakeContacts{}, lids, chatPN); got != "Nome Guardado" {
		t.Fatalf("got %q, want the stored name", got)
	}
	if got := resolveDirectChatName(context.Background(), store, fakeContacts{}, lids, chatLID); got != chatLID.User {
		t.Fatalf("got %q, want the chat's own JID user, never ours", got)
	}
}
