-- +goose Up
-- Turning a passkey on from the desktop app (ircord/issues#236). The app asks
-- for a hand-off for one of the account's passkeys and opens a browser page;
-- the page, signed in to the same account, takes the secret once with an
-- assertion of that passkey and seals it back to the app, so the app knows that
-- page made the result. A hand-off lasts a few minutes and is removed once
-- taken, with its passkey, with its account or by starting fresh.
CREATE TABLE IF NOT EXISTS e2ee_passkey_handoffs (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    passkey TEXT NOT NULL REFERENCES passkeys(id) ON DELETE CASCADE,
    secret BLOB NOT NULL,
    created_ns INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS e2ee_passkey_handoffs_owner ON e2ee_passkey_handoffs(owner);
CREATE INDEX IF NOT EXISTS e2ee_passkey_handoffs_created ON e2ee_passkey_handoffs(created_ns);
