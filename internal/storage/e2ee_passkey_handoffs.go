package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

// Passkey hand-offs (ircord/issues#236). The desktop app asks for one before it
// opens a browser page to turn a passkey on; the page, signed in to the same
// account, reads the secret once and seals it into what it sends the app. The
// app then knows that page made the result. A hand-off is single use and short
// lived.

const (
	// E2EEPasskeyHandoffLifetime is how long a hand-off can be read.
	E2EEPasskeyHandoffLifetime = 5 * time.Minute
	// E2EEMaxPasskeyHandoffs bounds the unexpired hand-offs of one account.
	E2EEMaxPasskeyHandoffs = 8
	// E2EEPasskeyHandoffSecretSize is the secret's length in bytes.
	E2EEPasskeyHandoffSecretSize = 32
)

// E2EEPasskeyHandoff is a hand-off's ID and secret.
type E2EEPasskeyHandoff struct {
	ID        string
	Secret    []byte
	ExpiresAt time.Time
}

// CreateE2EEPasskeyHandoff makes a hand-off with a random ID and secret for
// the account. It removes expired hand-offs first and returns ErrE2EELimit
// while the account has E2EEMaxPasskeyHandoffs unexpired ones.
func (s *Store) CreateE2EEPasskeyHandoff(owner string) (E2EEPasskeyHandoff, error) {
	var id [16]byte
	secret := make([]byte, E2EEPasskeyHandoffSecretSize)
	if _, err := rand.Read(id[:]); err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	if _, err := rand.Read(secret); err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	defer tx.Rollback()
	now := time.Now()
	oldest := now.Add(-E2EEPasskeyHandoffLifetime).UnixNano()
	if _, err = tx.Exec("DELETE FROM e2ee_passkey_handoffs WHERE created_ns<?", oldest); err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	var pending int
	if err = tx.QueryRow("SELECT count(*) FROM e2ee_passkey_handoffs WHERE owner=? AND created_ns>=?", owner, oldest).Scan(&pending); err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	if pending >= E2EEMaxPasskeyHandoffs {
		return E2EEPasskeyHandoff{}, ErrE2EELimit
	}
	h := E2EEPasskeyHandoff{ID: base64.RawURLEncoding.EncodeToString(id[:]), Secret: secret, ExpiresAt: now.Add(E2EEPasskeyHandoffLifetime)}
	if _, err = tx.Exec("INSERT INTO e2ee_passkey_handoffs(id,owner,secret,created_ns) VALUES(?,?,?,?)", h.ID, owner, h.Secret, now.UnixNano()); err != nil {
		return E2EEPasskeyHandoff{}, err
	}
	return h, tx.Commit()
}

// TakeE2EEPasskeyHandoff returns the secret of one of the account's unexpired
// hand-offs and removes it, so it can be read once. Another account's,
// an expired or an already read hand-off is ErrNotFound; another account's
// hand-off stays.
func (s *Store) TakeE2EEPasskeyHandoff(owner, id string) ([]byte, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM e2ee_passkey_handoffs WHERE created_ns<?", time.Now().Add(-E2EEPasskeyHandoffLifetime).UnixNano()); err != nil {
		return nil, err
	}
	var secret []byte
	err = tx.QueryRow("DELETE FROM e2ee_passkey_handoffs WHERE id=? AND owner=? RETURNING secret", id, owner).Scan(&secret)
	found := !errors.Is(err, sql.ErrNoRows)
	if found && err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return secret, nil
}
