package storage

import (
	"errors"
	"testing"
	"time"
)

// addTestPasskey gives owner a passkey on a fresh session.
func addTestPasskey(t *testing.T, s *Store, owner, id string) {
	t.Helper()
	session := owner + "-session-" + id
	if err := s.CreateVerifiedSession(session, owner, []byte(session), time.Now().Add(time.Hour), "hash", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPasskey(StoredPasskey{ID: id, Owner: owner, Name: "Key " + id, CredentialID: []byte("cred-" + id), Credential: []byte("{}")}, session, 20); err != nil {
		t.Fatal(err)
	}
}

func wrapCount(t *testing.T, s *Store, owner string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow("SELECT count(*) FROM e2ee_passkey_wraps WHERE owner=?", owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestE2EEPasskeyWrapsBelongToTheAccountsPasskeys(t *testing.T) {
	s := e2eeStore(t, "alice", "bob")
	if err := s.PutE2EEPasskeyWrap("alice", "k1", 1, []byte("wrap")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("without an identity: %v", err)
	}
	publishDevice(t, s, "alice", "one")
	publishDevice(t, s, "bob", "one")
	addTestPasskey(t, s, "alice", "k1")
	addTestPasskey(t, s, "alice", "k2")
	addTestPasskey(t, s, "bob", "b1")

	if err := s.PutE2EEPasskeyWrap("alice", "k1", 2, []byte("wrap")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("another generation: %v", err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "b1", 1, []byte("wrap")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account's passkey: %v", err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "missing", 1, []byte("wrap")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing passkey: %v", err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "k1", 1, []byte("wrap-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "k1", 1, []byte("wrap-1b")); err != nil {
		t.Fatalf("replacing a wrap: %v", err)
	}
	if _, err := s.E2EEPasskeyWrap("bob", "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob reads alice's wrap: %v", err)
	}
	if err := s.DeleteE2EEPasskeyWrap("bob", "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob deletes alice's wrap: %v", err)
	}
	w, err := s.E2EEPasskeyWrap("alice", "k1")
	if err != nil || string(w.Wrap) != "wrap-1b" || w.Generation != 1 || w.Name != "Key k1" || string(w.CredentialID) != "cred-k1" {
		t.Fatalf("wrap %+v %v", w, err)
	}
	list, err := s.E2EEPasskeyWraps("alice")
	if err != nil || len(list) != 1 || list[0].Passkey != "k1" {
		t.Fatalf("list %+v %v", list, err)
	}
	passkeys, err := s.Passkeys("alice")
	if err != nil || len(passkeys) != 2 || !passkeys[0].Wrapped || passkeys[1].Wrapped {
		t.Fatalf("passkeys %+v %v", passkeys, err)
	}
	if err = s.DeleteE2EEPasskeyWrap("alice", "k1"); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteE2EEPasskeyWrap("alice", "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
}

// A wrap lives as long as its passkey: removing the passkey, the operator's
// reset (which removes every passkey) and starting fresh each remove it.
func TestE2EEPasskeyWrapsGoWithTheirPasskeyAndIdentity(t *testing.T) {
	s := e2eeStore(t, "alice", "bob")
	publishDevice(t, s, "alice", "one")
	publishDevice(t, s, "bob", "one")
	for _, id := range []string{"k1", "k2", "k3"} {
		addTestPasskey(t, s, "alice", id)
		if err := s.PutE2EEPasskeyWrap("alice", id, 1, []byte("wrap-"+id)); err != nil {
			t.Fatal(err)
		}
	}
	addTestPasskey(t, s, "bob", "b1")
	if err := s.PutE2EEPasskeyWrap("bob", "b1", 1, []byte("wrap")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutE2EERecord("alice", 1, 1, []byte("record")); err != nil {
		t.Fatal(err)
	}

	if err := s.DeletePasskey("alice", "k1"); err != nil {
		t.Fatal(err)
	}
	if n := wrapCount(t, s, "alice"); n != 2 {
		t.Fatalf("after removing a passkey: %d wraps", n)
	}
	// The operator's password reset removes the passkeys and so the wraps, but
	// keeps the identity and the record.
	if _, err := s.DeletePasskeys("alice"); err != nil {
		t.Fatal(err)
	}
	if n := wrapCount(t, s, "alice"); n != 0 {
		t.Fatalf("after the reset: %d wraps", n)
	}
	if _, err := s.E2EERecord("alice"); err != nil {
		t.Fatalf("the reset removed the record: %v", err)
	}
	if n := wrapCount(t, s, "bob"); n != 1 {
		t.Fatalf("alice's reset touched bob: %d wraps", n)
	}

	// Starting fresh removes the wraps and the record of the old identity.
	addTestPasskey(t, s, "alice", "k4")
	if err := s.PutE2EEPasskeyWrap("alice", "k4", 1, []byte("wrap")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishE2EEIdentity("alice", []byte("new"), true); err != nil {
		t.Fatal(err)
	}
	if n := wrapCount(t, s, "alice"); n != 0 {
		t.Fatalf("after starting fresh: %d wraps", n)
	}
	if _, err := s.E2EERecord("alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after starting fresh, the record: %v", err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "k4", 1, []byte("old")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("a wrap of the old identity: %v", err)
	}
	if err := s.PutE2EEPasskeyWrap("alice", "k4", 2, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if n := wrapCount(t, s, "bob"); n != 1 {
		t.Fatalf("alice's fresh start touched bob: %d wraps", n)
	}
}

func TestE2EERecordCounterOnlyGoesUp(t *testing.T) {
	s := e2eeStore(t, "alice")
	if _, _, err := s.PutE2EERecord("alice", 1, 1, []byte("r1")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("without an identity: %v", err)
	}
	publishDevice(t, s, "alice", "one")
	if _, err := s.E2EERecord("alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before any record: %v", err)
	}
	first, changed, err := s.PutE2EERecord("alice", 1, 5, []byte("r5"))
	if err != nil || !changed || first.Counter != 5 || string(first.Record) != "r5" {
		t.Fatal(first, changed, err)
	}
	again, changed, err := s.PutE2EERecord("alice", 1, 5, []byte("r5"))
	if err != nil || changed || !again.UpdatedAt.Equal(first.UpdatedAt) || again.Counter != 5 {
		t.Fatalf("the same record again: %+v %v %v", again, changed, err)
	}
	if _, _, err := s.PutE2EERecord("alice", 1, 5, []byte("other")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("another record with the same counter: %v", err)
	}
	if _, _, err := s.PutE2EERecord("alice", 1, 4, []byte("r4")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("a lower counter: %v", err)
	}
	if _, _, err := s.PutE2EERecord("alice", 2, 6, []byte("r6")); !errors.Is(err, ErrE2EEConflict) {
		t.Fatalf("another generation: %v", err)
	}
	if _, changed, err := s.PutE2EERecord("alice", 1, 7, []byte("r7")); err != nil || !changed {
		t.Fatal(changed, err)
	}
	r, err := s.E2EERecord("alice")
	if err != nil || r.Counter != 7 || string(r.Record) != "r7" || r.Generation != 1 {
		t.Fatalf("record %+v %v", r, err)
	}
}
