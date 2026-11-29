-- +goose Up
-- Adding a device to encrypted chats with a passkey (ircord/issues#236). Both
-- blobs are sealed by the account's clients: the server stores them and can
-- open neither.

-- An enabled passkey's wrap: the identity key's seed, sealed under a secret
-- only that passkey can produce. It goes with its passkey, so removing the
-- passkey or an operator's password reset removes it; starting fresh removes it
-- with the old identity.
CREATE TABLE IF NOT EXISTS e2ee_passkey_wraps (
    passkey TEXT PRIMARY KEY REFERENCES passkeys(id) ON DELETE CASCADE,
    owner TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL,
    wrap BLOB NOT NULL,
    created_ns INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS e2ee_passkey_wraps_owner ON e2ee_passkey_wraps(owner);

-- The account record: verification marks, encrypted conversations and how each
-- device was added, sealed under the identity key. A record replaces only one
-- with a lower counter. Starting fresh removes it with the old identity.
CREATE TABLE IF NOT EXISTS e2ee_records (
    owner TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL,
    counter INTEGER NOT NULL,
    record BLOB NOT NULL,
    updated_ns INTEGER NOT NULL
);
