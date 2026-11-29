package storage

import (
	"database/sql"
	"errors"
	"time"
)

// ErrPasskeyLimit means the account already has the most passkeys it can hold.
var ErrPasskeyLimit = errors.New("passkey limit reached")

// ErrPasskeyTaken means another passkey record already holds the credential ID.
var ErrPasskeyTaken = errors.New("passkey already registered")

// StoredPasskey is one passkey of an account. Credential is the WebAuthn credential record
// as JSON; it holds only public key material.
type StoredPasskey struct {
	ID, Owner, Name   string
	CredentialID      []byte
	Credential        []byte
	CreatedAt, UsedAt time.Time
	// Wrapped reports that the passkey has an encryption wrap, so it can add devices to
	// the account's encrypted chats.
	Wrapped bool
}

// AddPasskey saves a new passkey for an account, while the session that added it is still
// signed in and the account has fewer than limit passkeys. The session check is part of the
// insert, so a passkey can't be added after a password reset has signed the session out.
func (s *Store) AddPasskey(p StoredPasskey, session string, limit int) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRow("SELECT count(*) FROM passkeys WHERE owner=?", p.Owner).Scan(&count); err != nil {
		return err
	}
	if count >= limit {
		return ErrPasskeyLimit
	}
	var taken bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM passkeys WHERE credential_id=?)", p.CredentialID).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrPasskeyTaken
	}
	now := time.Now()
	result, err := tx.Exec(`INSERT INTO passkeys(id,owner,credential_id,credential,name,created_ns)
 SELECT ?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM sessions s JOIN accounts a ON a.id=s.owner
 WHERE s.id=? AND s.owner=? AND s.revoked=0 AND s.expires_ns>? AND a.deleted=0)`,
		p.ID, p.Owner, p.CredentialID, p.Credential, p.Name, now.UnixNano(), session, p.Owner, now.UnixNano())
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	return tx.Commit()
}

func scanPasskey(scan func(...any) error) (StoredPasskey, error) {
	var p StoredPasskey
	var created, used int64
	if err := scan(&p.ID, &p.Owner, &p.CredentialID, &p.Credential, &p.Name, &created, &used, &p.Wrapped); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return p, ErrNotFound
		}
		return p, err
	}
	p.CreatedAt = time.Unix(0, created).UTC()
	if used != 0 {
		p.UsedAt = time.Unix(0, used).UTC()
	}
	return p, nil
}

const passkeyColumns = "p.id,p.owner,p.credential_id,p.credential,p.name,p.created_ns,p.last_used_ns,EXISTS(SELECT 1 FROM e2ee_passkey_wraps w WHERE w.passkey=p.id)"

// Passkeys lists an account's passkeys, oldest first.
func (s *Store) Passkeys(owner string) ([]StoredPasskey, error) {
	rows, err := s.DB.Query("SELECT "+passkeyColumns+" FROM passkeys p WHERE p.owner=? ORDER BY p.created_ns, p.id", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredPasskey{}
	for rows.Next() {
		p, err := scanPasskey(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PasskeyByCredentialID finds the passkey an authenticator presented, on a live account.
func (s *Store) PasskeyByCredentialID(credentialID []byte) (StoredPasskey, error) {
	return scanPasskey(s.DB.QueryRow("SELECT "+passkeyColumns+" FROM passkeys p JOIN accounts a ON a.id=p.owner WHERE p.credential_id=? AND a.deleted=0", credentialID).Scan)
}

// UsePasskey records a sign-in with a passkey and its updated credential record.
func (s *Store) UsePasskey(id string, credential []byte) error {
	_, err := s.DB.Exec("UPDATE passkeys SET credential=?, last_used_ns=? WHERE id=?", credential, time.Now().UnixNano(), id)
	return err
}

// RenamePasskey changes the name of one of an account's passkeys.
func (s *Store) RenamePasskey(owner, id, name string) error {
	result, err := s.DB.Exec("UPDATE passkeys SET name=? WHERE owner=? AND id=?", name, owner, id)
	return oneRow(result, err)
}

// DeletePasskey removes one of an account's passkeys.
func (s *Store) DeletePasskey(owner, id string) error {
	result, err := s.DB.Exec("DELETE FROM passkeys WHERE owner=? AND id=?", owner, id)
	return oneRow(result, err)
}

// DeletePasskeys removes every passkey of an account and reports how many there were.
func (s *Store) DeletePasskeys(owner string) (int, error) {
	result, err := s.DB.Exec("DELETE FROM passkeys WHERE owner=?", owner)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// AccountByID returns a live account and its password hash.
func (s *Store) AccountByID(owner string) (Account, string, error) {
	var a Account
	var hash sql.NullString
	var created, seen int64
	err := s.DB.QueryRow("SELECT id,COALESCE(username,''),password_hash,created_ns,last_seen_ns,onboarding_network_id FROM accounts WHERE id=? AND deleted=0 AND last_seen_ns>?", owner, time.Now().Add(-AccountRetention).UnixNano()).Scan(&a.ID, &a.Username, &hash, &created, &seen, &a.OnboardingNetworkID)
	accountDates(&a, created, seen)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return a, hash.String, err
}

func oneRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}
