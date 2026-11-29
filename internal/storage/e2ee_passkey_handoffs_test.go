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

func TestE2EEPasskeyHandoffs(t *testing.T) {
	s := e2eeStore(t, "alice", "bob")
	h, err := s.CreateE2EEPasskeyHandoff("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("bob", h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob took alice's hand-off: %v", err)
	}
	secret, err := s.TakeE2EEPasskeyHandoff("alice", h.ID)
	if err != nil || !bytes.Equal(secret, h.Secret) || len(secret) != E2EEPasskeyHandoffSecretSize {
		t.Fatalf("took %x, %v", secret, err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("alice", h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read twice: %v", err)
	}

	// Expired hand-offs are refused and cleaned up, also for other accounts.
	old, _ := s.CreateE2EEPasskeyHandoff("alice")
	if _, err = s.CreateE2EEPasskeyHandoff("bob"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec("UPDATE e2ee_passkey_handoffs SET created_ns=?", time.Now().Add(-E2EEPasskeyHandoffLifetime-time.Second).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.TakeE2EEPasskeyHandoff("alice", old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("took an expired hand-off: %v", err)
	}
	if countHandoffs(t, s, "alice")+countHandoffs(t, s, "bob") != 0 {
		t.Fatal("expired hand-offs stayed")
	}

	// The per-account bound.
	for i := 0; i < E2EEMaxPasskeyHandoffs; i++ {
		if _, err = s.CreateE2EEPasskeyHandoff("alice"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.CreateE2EEPasskeyHandoff("alice"); !errors.Is(err, ErrE2EELimit) {
		t.Fatalf("over the bound: %v", err)
	}
	if _, err = s.CreateE2EEPasskeyHandoff("bob"); err != nil {
		t.Fatal(err)
	}

	// Creating removes expired hand-offs, and they don't count toward the bound.
	if _, err = s.DB.Exec("UPDATE e2ee_passkey_handoffs SET created_ns=? WHERE owner='alice'", time.Now().Add(-E2EEPasskeyHandoffLifetime-time.Second).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateE2EEPasskeyHandoff("alice"); err != nil {
		t.Fatalf("expired hand-offs counted toward the bound: %v", err)
	}
	if n := countHandoffs(t, s, "alice"); n != 1 {
		t.Fatalf("creating kept %d hand-offs, want 1", n)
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
