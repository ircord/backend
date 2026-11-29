-- +goose Up
-- Passkeys an account signs in with (ircord/issues#235). credential is the
-- WebAuthn credential record as JSON: its public key, flags and signature
-- counter. The server never holds a passkey's private key.
CREATE TABLE IF NOT EXISTS passkeys (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    credential_id BLOB NOT NULL UNIQUE,
    credential BLOB NOT NULL,
    name TEXT NOT NULL,
    created_ns INTEGER NOT NULL,
    last_used_ns INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS passkeys_owner ON passkeys(owner);
