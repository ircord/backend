package storage

import (
	"bytes"
	"database/sql"
	"errors"
	"time"
)

// Passkey wraps and the account record (ircord/issues#236). A wrap seals the
// identity key's seed under a secret only one passkey can produce; the record
// seals what a new device needs besides its certificate. Both are opaque: the
// store checks whose they are, which identity generation they were made under
// and that the record's counter goes up, never what they contain.

// E2EEPasskeyWrap is the wrap stored for one of the account's passkeys, with
// what a client needs to ask that passkey for its secret.
type E2EEPasskeyWrap struct {
	Passkey      string
	Name         string
	CredentialID []byte
	Generation   int64
	Wrap         []byte
	CreatedAt    time.Time
}

// E2EERecord is the account record and its counter.
type E2EERecord struct {
	Generation int64
	Counter    int64
	Record     []byte
	UpdatedAt  time.Time
}

// currentGeneration checks that the account has an identity of the given
// generation, and returns ErrE2EEConflict when it has none or another.
func currentGeneration(tx *sql.Tx, owner string, generation int64) error {
	var current int64
	err := tx.QueryRow("SELECT generation FROM e2ee_identities WHERE owner=?", owner).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current != generation {
		return ErrE2EEConflict
	}
	return err
}

// PutE2EEPasskeyWrap stores the wrap for one of the account's passkeys, made
// under the identity generation the caller names, in place of any earlier wrap
// for that passkey. It returns ErrNotFound when the passkey isn't the account's.
func (s *Store) PutE2EEPasskeyWrap(owner, passkey string, generation int64, wrap []byte) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = currentGeneration(tx, owner, generation); err != nil {
		return err
	}
	result, err := tx.Exec(`INSERT INTO e2ee_passkey_wraps(passkey,owner,generation,wrap,created_ns)
 SELECT id,owner,?,?,? FROM passkeys WHERE id=? AND owner=?
 ON CONFLICT(passkey) DO UPDATE SET generation=excluded.generation,wrap=excluded.wrap,created_ns=excluded.created_ns`,
		generation, wrap, time.Now().UnixNano(), passkey, owner)
	if err = oneRow(result, err); err != nil {
		return err
	}
	return tx.Commit()
}

const passkeyWrapColumns = "w.passkey,p.name,p.credential_id,w.generation,w.wrap,w.created_ns"

func scanPasskeyWrap(scan func(...any) error) (E2EEPasskeyWrap, error) {
	var w E2EEPasskeyWrap
	var created int64
	if err := scan(&w.Passkey, &w.Name, &w.CredentialID, &w.Generation, &w.Wrap, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return w, ErrNotFound
		}
		return w, err
	}
	w.CreatedAt = unixTime(created)
	return w, nil
}

// E2EEPasskeyWraps lists the account's wraps, oldest passkey first.
func (s *Store) E2EEPasskeyWraps(owner string) ([]E2EEPasskeyWrap, error) {
	rows, err := s.DB.Query("SELECT "+passkeyWrapColumns+" FROM e2ee_passkey_wraps w JOIN passkeys p ON p.id=w.passkey WHERE w.owner=? ORDER BY p.created_ns, p.id", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []E2EEPasskeyWrap{}
	for rows.Next() {
		w, err := scanPasskeyWrap(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// E2EEPasskeyWrap returns the wrap for one of the account's passkeys, or ErrNotFound.
func (s *Store) E2EEPasskeyWrap(owner, passkey string) (E2EEPasskeyWrap, error) {
	return scanPasskeyWrap(s.DB.QueryRow("SELECT "+passkeyWrapColumns+" FROM e2ee_passkey_wraps w JOIN passkeys p ON p.id=w.passkey WHERE w.owner=? AND w.passkey=?", owner, passkey).Scan)
}

// DeleteE2EEPasskeyWrap removes the wrap for one of the account's passkeys.
func (s *Store) DeleteE2EEPasskeyWrap(owner, passkey string) error {
	result, err := s.DB.Exec("DELETE FROM e2ee_passkey_wraps WHERE owner=? AND passkey=?", owner, passkey)
	return oneRow(result, err)
}

// PutE2EERecord stores the account record made under the identity generation
// the caller names. It replaces only a record with a lower counter; the same
// record again changes nothing. It returns the record now stored, read in the
// same transaction, and reports whether it changed.
func (s *Store) PutE2EERecord(owner string, generation, counter int64, record []byte) (E2EERecord, bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return E2EERecord{}, false, err
	}
	defer tx.Rollback()
	if err = currentGeneration(tx, owner, generation); err != nil {
		return E2EERecord{}, false, err
	}
	var stored E2EERecord
	var updated int64
	err = tx.QueryRow("SELECT generation,counter,record,updated_ns FROM e2ee_records WHERE owner=?", owner).Scan(&stored.Generation, &stored.Counter, &stored.Record, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return E2EERecord{}, false, err
	case stored.Counter == counter && bytes.Equal(stored.Record, record):
		stored.UpdatedAt = unixTime(updated)
		return stored, false, nil
	case counter <= stored.Counter:
		return E2EERecord{}, false, ErrE2EEConflict
	}
	now := time.Now().UnixNano()
	if _, err = tx.Exec(`INSERT INTO e2ee_records(owner,generation,counter,record,updated_ns) VALUES(?,?,?,?,?)
		ON CONFLICT(owner) DO UPDATE SET generation=excluded.generation,counter=excluded.counter,record=excluded.record,updated_ns=excluded.updated_ns`,
		owner, generation, counter, record, now); err != nil {
		return E2EERecord{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return E2EERecord{}, false, err
	}
	return E2EERecord{Generation: generation, Counter: counter, Record: record, UpdatedAt: unixTime(now)}, true, nil
}

// E2EERecord returns the account record, or ErrNotFound.
func (s *Store) E2EERecord(owner string) (E2EERecord, error) {
	var r E2EERecord
	var updated int64
	err := s.DB.QueryRow("SELECT generation,counter,record,updated_ns FROM e2ee_records WHERE owner=?", owner).Scan(&r.Generation, &r.Counter, &r.Record, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.UpdatedAt = unixTime(updated)
	return r, err
}
