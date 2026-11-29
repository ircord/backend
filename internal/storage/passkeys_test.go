package storage

import (
	"errors"
	"testing"
	"time"
)

// The session check is part of the insert, so a passkey started on a session that a reset
// or sign-out has since ended is never saved, whatever the service checked before.
func TestAddPasskeyNeedsAnActiveSession(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateUser("owner", "alice", "hash"); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVerifiedSession("live", "owner", []byte("live-token"), time.Now().Add(time.Hour), "hash", "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVerifiedSession("ended", "owner", []byte("ended-token"), time.Now().Add(time.Hour), "hash", "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeSession("owner", "ended"); err != nil {
		t.Fatal(err)
	}
	key := func(id string) StoredPasskey {
		return StoredPasskey{ID: id, Owner: "owner", Name: "Key", CredentialID: []byte(id), Credential: []byte("{}")}
	}
	if err := store.AddPasskey(key("on-ended"), "ended", 20); !errors.Is(err, ErrNotFound) {
		t.Fatal("a passkey was added on a revoked session", err)
	}
	if err := store.AddPasskey(key("on-missing"), "missing", 20); !errors.Is(err, ErrNotFound) {
		t.Fatal("a passkey was added without a session", err)
	}
	if err := store.AddPasskey(key("on-live"), "live", 20); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeleting("owner"); err != nil {
		t.Fatal(err)
	}
	if err := store.AddPasskey(key("on-deleting"), "live", 20); !errors.Is(err, ErrNotFound) {
		t.Fatal("a passkey was added to an account being deleted", err)
	}
	var n int
	if err := store.DB.QueryRow("SELECT count(*) FROM passkeys").Scan(&n); err != nil || n != 1 {
		t.Fatal("unexpected passkey rows", n, err)
	}
}
