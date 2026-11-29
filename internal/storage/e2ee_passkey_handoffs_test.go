package storage

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func countHandoffs(t *testing.T, s *Store, owner string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow("SELECT count(*) FROM e2ee_passkey_handoffs WHERE owner=?", owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func ageHandoffs(t *testing.T, s *Store, owner string) {
	t.Helper()
	if _, err := s.DB.Exec("UPDATE e2ee_passkey_handoffs SET created_ns=? WHERE owner=?", time.Now().Add(-E2EEPasskeyHandoffLifetime-time.Second).UnixNano(), owner); err != nil {
		t.Fatal(err)
	}
}

func TestE2EEPasskeyHandoffs(t *testing.T) {
	s := e2eeStore(t, "alice", "bob")
	addTestPasskey(t, s, "alice", "k1")
	addTestPasskey(t, s, "alice", "k2")
	addTestPasskey(t, s, "bob", "b1")

	// A hand-off is for one of the account's own passkeys.
	if _, err := s.CreateE2EEPasskeyHandoff("alice", "b1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("alice made a hand-off for bob's passkey: %v", err)
	}
	h, err := s.CreateE2EEPasskeyHandoff("alice", "k1")
	if err != nil || h.Passkey != "k1" {
		t.Fatalf("created %+v, %v", h, err)
	}
	if p, err := s.E2EEPasskeyHandoffPasskey("alice", h.ID); err != nil || p != "k1" {
		t.Fatalf("passkey %q, %v", p, err)
	}
	if _, err = s.E2EEPasskeyHandoffPasskey("bob", h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob saw alice's hand-off: %v", err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("bob", h.ID, "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob took alice's hand-off: %v", err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("alice", h.ID, "k2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("took the hand-off for another passkey: %v", err)
	}
	secret, err := s.TakeE2EEPasskeyHandoff("alice", h.ID, "k1")
	if err != nil || !bytes.Equal(secret, h.Secret) || len(secret) != E2EEPasskeyHandoffSecretSize {
		t.Fatalf("took %x, %v", secret, err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("alice", h.ID, "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("taken twice: %v", err)
	}
	if _, err = s.E2EEPasskeyHandoffPasskey("alice", h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a taken hand-off is still there: %v", err)
	}

	// Expired hand-offs are refused and cleaned up, also for other accounts.
	old, _ := s.CreateE2EEPasskeyHandoff("alice", "k1")
	if _, err = s.CreateE2EEPasskeyHandoff("bob", "b1"); err != nil {
		t.Fatal(err)
	}
	ageHandoffs(t, s, "alice")
	ageHandoffs(t, s, "bob")
	if _, err = s.E2EEPasskeyHandoffPasskey("alice", old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired hand-off is still offered: %v", err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("alice", old.ID, "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("took an expired hand-off: %v", err)
	}
	if countHandoffs(t, s, "alice")+countHandoffs(t, s, "bob") != 0 {
		t.Fatal("expired hand-offs stayed")
	}

	// The per-account bound.
	for i := 0; i < E2EEMaxPasskeyHandoffs; i++ {
		if _, err = s.CreateE2EEPasskeyHandoff("alice", "k1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.CreateE2EEPasskeyHandoff("alice", "k2"); !errors.Is(err, ErrE2EELimit) {
		t.Fatalf("over the bound: %v", err)
	}
	if _, err = s.CreateE2EEPasskeyHandoff("bob", "b1"); err != nil {
		t.Fatal(err)
	}

	// Creating removes expired hand-offs, and they don't count toward the bound.
	ageHandoffs(t, s, "alice")
	if _, err = s.CreateE2EEPasskeyHandoff("alice", "k2"); err != nil {
		t.Fatalf("expired hand-offs counted toward the bound: %v", err)
	}
	if n := countHandoffs(t, s, "alice"); n != 1 {
		t.Fatalf("creating kept %d hand-offs, want 1", n)
	}

	// Removing the passkey removes its hand-offs.
	if _, err = s.CreateE2EEPasskeyHandoff("alice", "k1"); err != nil {
		t.Fatal(err)
	}
	if err = s.DeletePasskey("alice", "k2"); err != nil {
		t.Fatal(err)
	}
	if n := countHandoffs(t, s, "alice"); n != 1 {
		t.Fatalf("removing the passkey left %d hand-offs, want 1", n)
	}

	// Starting fresh removes the account's hand-offs.
	if _, err = s.PublishE2EEIdentity("alice", []byte("key"), false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishE2EEIdentity("alice", []byte("new"), true); err != nil {
		t.Fatal(err)
	}
	if n := countHandoffs(t, s, "alice"); n != 0 {
		t.Fatalf("starting fresh kept %d hand-offs", n)
	}
	if n := countHandoffs(t, s, "bob"); n != 1 {
		t.Fatalf("alice starting fresh touched bob: %d hand-offs", n)
	}
}
