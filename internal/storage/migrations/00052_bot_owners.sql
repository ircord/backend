-- +goose Up
-- The account that manages a bot account. A bot has one owner: bot_id is the key. Both sides
-- are bound to immutable account IDs, so a later account that reuses a name never inherits a
-- link. source is 'password' (the owner proved the bot's password), 'handover' (the former
-- owner handed the bot over) or 'admin' (a server owner assigned the owner); granted_by is the
-- username of the account that made the link.
-- offered_to is the account the owner offered the bot to, until it accepts or declines.
CREATE TABLE IF NOT EXISTS bot_owners (
    bot_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    granted_by TEXT NOT NULL DEFAULT '',
    granted_ns INTEGER NOT NULL,
    offered_to TEXT REFERENCES accounts(id) ON DELETE SET NULL,
    offered_ns INTEGER NOT NULL DEFAULT 0,
    CHECK (bot_id <> owner_id)
);
CREATE INDEX IF NOT EXISTS bot_owners_owner ON bot_owners(owner_id);
CREATE INDEX IF NOT EXISTS bot_owners_offered ON bot_owners(offered_to);
-- A bot's activity list reads the owner log by target; every bot profile save adds a row.
CREATE INDEX IF NOT EXISTS owner_audit_target ON owner_audit(target, created_ns DESC);
