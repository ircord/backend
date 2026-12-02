package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Bot owner sources, as stored in bot_owners.source.
const (
	BotOwnerFromPassword = "password"
	BotOwnerFromHandover = "handover"
	BotOwnerFromAdmin    = "admin"
)

// MaxBotsPerOwner keeps one account from collecting bots without bound.
const MaxBotsPerOwner = 20

// BotOfferLifetime is how long an offer to hand a bot over can be accepted.
const BotOfferLifetime = 7 * 24 * time.Hour

var (
	ErrBotIsServerOwner = errors.New("a server owner’s account can’t be managed as a bot")
	ErrBotManagesBots   = errors.New("an account that manages bots can’t be a bot")
	ErrOwnerIsBot       = errors.New("a bot can’t manage other bots")
	ErrBotHasOwner      = errors.New("this bot already has an owner; ask them to hand it over")
	ErrBotLimit         = errors.New("that account already manages the most bots an account can have")
)

// BotOwner is the account that manages a bot.
type BotOwner struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Source    string    `json:"source" enum:"password,handover,admin"`
	GrantedBy string    `json:"grantedBy,omitempty" doc:"Username of the account that made the link: the owner, the former owner after a hand-over, or the server owner who assigned the owner."`
	GrantedAt time.Time `json:"grantedAt"`
}

// BotOffer is an offer to hand a bot over that is not answered yet.
type BotOffer struct {
	ID        string    `json:"id" doc:"The account the bot is offered to."`
	Username  string    `json:"username"`
	OfferedAt time.Time `json:"offeredAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Bot is a managed bot account. It holds no credentials.
type Bot struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"createdAt"`
	Sessions  int       `json:"sessions" minimum:"0" doc:"IRCord sign-ins of the bot account that are still valid."`
	Owner     BotOwner  `json:"owner"`
	Offer     *BotOffer `json:"offer,omitempty"`
}

// botAudited lists the owner_audit actions that describe a bot.
const botAudited = "'bot-link','bot-assign','bot-unlink','bot-handover','bot-profile','bot-password','bot-delete'"

// botSelect loads a Bot with one query. A link counts only while the bot and its owner are live:
// a deleted account keeps its row until clean-up finishes. An offer counts only while it is
// recent and the offered account is live. The first two placeholders are the session cut-off and
// the offer cut-off, in that order.
const botSelect = `SELECT a.id, a.username, a.created_ns,
	(SELECT count(*) FROM sessions s WHERE s.owner=a.id AND s.revoked=0 AND s.expires_ns>?),
	o.id, o.username, b.source, b.granted_by, b.granted_ns, t.id, t.username, b.offered_ns
	FROM bot_owners b
	JOIN accounts a ON a.id=b.bot_id AND a.deleted=0 AND a.username IS NOT NULL
	JOIN accounts o ON o.id=b.owner_id AND o.deleted=0 AND o.username IS NOT NULL
	LEFT JOIN accounts t ON t.id=b.offered_to AND t.deleted=0 AND t.username IS NOT NULL AND b.offered_ns>?`

func scanBot(row interface{ Scan(...any) error }) (Bot, error) {
	var b Bot
	var created, granted, offered int64
	var offerID, offerName sql.NullString
	if err := row.Scan(&b.ID, &b.Username, &created, &b.Sessions, &b.Owner.ID, &b.Owner.Username, &b.Owner.Source, &b.Owner.GrantedBy, &granted, &offerID, &offerName, &offered); err != nil {
		return b, err
	}
	b.CreatedAt, b.Owner.GrantedAt = time.Unix(0, created).UTC(), time.Unix(0, granted).UTC()
	if offerID.Valid {
		at := time.Unix(0, offered).UTC()
		b.Offer = &BotOffer{ID: offerID.String, Username: offerName.String, OfferedAt: at, ExpiresAt: at.Add(BotOfferLifetime)}
	}
	return b, nil
}

func botCutoffs() (sessions, offers int64) {
	now := time.Now()
	return now.UnixNano(), now.Add(-BotOfferLifetime).UnixNano()
}

func (s *Store) queryBots(ctx context.Context, where string, limit int, args ...any) ([]Bot, error) {
	sessions, offers := botCutoffs()
	query := botSelect + " WHERE " + where + " ORDER BY lower(a.username)"
	all := append([]any{sessions, offers}, args...)
	if limit > 0 {
		query += " LIMIT ?"
		all = append(all, limit)
	}
	rows, err := s.DB.QueryContext(ctx, query, all...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bot{}
	for rows.Next() {
		b, err := scanBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// botLinkRules runs the checks that every new link shares, inside tx, in order: both accounts
// are live, the bot isn't a server owner, and neither side breaks the rule that ownership ends
// at a person.
func botLinkRules(tx *sql.Tx, botID, ownerID string) error {
	var live int
	if err := tx.QueryRow("SELECT count(*) FROM accounts WHERE id IN (?,?) AND deleted=0 AND username IS NOT NULL", botID, ownerID).Scan(&live); err != nil {
		return err
	}
	if live != 2 {
		return ErrNotFound
	}
	var found bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM server_owners WHERE account_id=?)", botID).Scan(&found); err != nil {
		return err
	}
	if found {
		return ErrBotIsServerOwner
	}
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners WHERE owner_id=?)", botID).Scan(&found); err != nil {
		return err
	}
	if found {
		return ErrBotManagesBots
	}
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners WHERE bot_id=?)", ownerID).Scan(&found); err != nil {
		return err
	}
	if found {
		return ErrOwnerIsBot
	}
	return nil
}

// botLimit reports ErrBotLimit when ownerID already manages MaxBotsPerOwner live bots.
func botLimit(tx *sql.Tx, ownerID string) error {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM bot_owners b JOIN accounts a ON a.id=b.bot_id AND a.deleted=0 WHERE b.owner_id=?", ownerID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxBotsPerOwner {
		return ErrBotLimit
	}
	return nil
}

// LinkBotOwner makes ownerID the owner of a bot whose password the owner proved. A bot that
// already has a live owner is refused, also for the same password. Linking again with the same
// owner changes nothing and reports created=false.
func (s *Store) LinkBotOwner(botID, ownerID, source, grantedBy string) (created bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = botLinkRules(tx, botID, ownerID); err != nil {
		return false, err
	}
	var current string
	var currentLive bool
	err = tx.QueryRow("SELECT b.owner_id, o.deleted=0 FROM bot_owners b JOIN accounts o ON o.id=b.owner_id WHERE b.bot_id=?", botID).Scan(&current, &currentLive)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case current == ownerID:
		return false, nil
	case currentLive:
		return false, ErrBotHasOwner
	default:
		if _, err = tx.Exec("DELETE FROM bot_owners WHERE bot_id=?", botID); err != nil {
			return false, err
		}
	}
	if err = botLimit(tx, ownerID); err != nil {
		return false, err
	}
	now := time.Now().UnixNano()
	if _, err = tx.Exec("INSERT INTO bot_owners(bot_id,owner_id,source,granted_by,granted_ns) VALUES(?,?,?,?,?)", botID, ownerID, source, grantedBy, now); err != nil {
		return false, err
	}
	if _, err = tx.Exec("UPDATE accounts SET last_seen_ns=? WHERE id=?", now, botID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// AssignBotOwner is LinkBotOwner for a server owner: it takes the bot from a former owner
// without the bot's password and reports that owner's username. A pending offer is dropped.
func (s *Store) AssignBotOwner(botID, ownerID, grantedBy string) (former string, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = botLinkRules(tx, botID, ownerID); err != nil {
		return "", err
	}
	var current, name string
	err = tx.QueryRow("SELECT b.owner_id, COALESCE(o.username,'') FROM bot_owners b JOIN accounts o ON o.id=b.owner_id WHERE b.bot_id=?", botID).Scan(&current, &name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	case current == ownerID:
		return "", nil
	default:
		former = name
	}
	if err = botLimit(tx, ownerID); err != nil {
		return "", err
	}
	now := time.Now().UnixNano()
	if _, err = tx.Exec(`INSERT INTO bot_owners(bot_id,owner_id,source,granted_by,granted_ns) VALUES(?,?,?,?,?)
		ON CONFLICT(bot_id) DO UPDATE SET owner_id=excluded.owner_id, source=excluded.source, granted_by=excluded.granted_by, granted_ns=excluded.granted_ns, offered_to=NULL, offered_ns=0`,
		botID, ownerID, BotOwnerFromAdmin, grantedBy, now); err != nil {
		return "", err
	}
	if _, err = tx.Exec("UPDATE accounts SET last_seen_ns=? WHERE id=?", now, botID); err != nil {
		return "", err
	}
	return former, tx.Commit()
}

// UnlinkBot removes a bot's owner. The account stays and becomes a normal account.
func (s *Store) UnlinkBot(botID string) (removed bool, err error) {
	result, err := s.DB.Exec("DELETE FROM bot_owners WHERE bot_id=?", botID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// IsBotOwner reports whether ownerID manages the bot, while both accounts are live.
func (s *Store) IsBotOwner(botID, ownerID string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM bot_owners b
		JOIN accounts a ON a.id=b.bot_id AND a.deleted=0
		JOIN accounts o ON o.id=b.owner_id AND o.deleted=0
		WHERE b.bot_id=? AND b.owner_id=?)`, botID, ownerID).Scan(&ok)
	return ok, err
}

// IsManagedBot reports whether an account is a bot with a live owner.
func (s *Store) IsManagedBot(accountID string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners b JOIN accounts o ON o.id=b.owner_id AND o.deleted=0 WHERE b.bot_id=?)", accountID).Scan(&ok)
	return ok, err
}

// ManagedBotIDs lists every bot that has a live owner and a live account.
func (s *Store) ManagedBotIDs() ([]string, error) {
	rows, err := s.DB.Query(`SELECT b.bot_id FROM bot_owners b
		JOIN accounts a ON a.id=b.bot_id AND a.deleted=0
		JOIN accounts o ON o.id=b.owner_id AND o.deleted=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Bot returns one managed bot. It is ErrNotFound unless the account is live and has a live owner.
func (s *Store) Bot(ctx context.Context, botID string) (Bot, error) {
	bots, err := s.queryBots(ctx, "b.bot_id=?", 1, botID)
	if err != nil {
		return Bot{}, err
	}
	if len(bots) == 0 {
		return Bot{}, ErrNotFound
	}
	return bots[0], nil
}

// BotsOf lists the bots an account manages, by name.
func (s *Store) BotsOf(ctx context.Context, ownerID string) ([]Bot, error) {
	return s.queryBots(ctx, "b.owner_id=?", 0, ownerID)
}

// Bots lists every managed bot, by name, up to limit.
func (s *Store) Bots(ctx context.Context, limit int) ([]Bot, error) {
	return s.queryBots(ctx, "1=1", limit)
}

// BotOwnerByUsername returns the owner of the live account with the username. It reports false
// when the account has none.
func (s *Store) BotOwnerByUsername(ctx context.Context, username string) (BotOwner, bool, error) {
	bots, err := s.queryBots(ctx, "a.username=? COLLATE NOCASE", 1, username)
	if err != nil || len(bots) == 0 {
		return BotOwner{}, false, err
	}
	return bots[0].Owner, true, nil
}

// BotIDsOwnedBy lists the bots of an owner. It ignores the owner's deleted flag: it is called
// while that account is being deleted.
func (s *Store) BotIDsOwnedBy(ownerID string) ([]string, error) {
	rows, err := s.DB.Query("SELECT bot_id FROM bot_owners WHERE owner_id=?", ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OfferBot records an offer to hand a bot to another account. A new offer replaces an earlier one.
func (s *Store) OfferBot(botID, ownerID, toID string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var found bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners WHERE bot_id=? AND owner_id=?)", botID, ownerID).Scan(&found); err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM accounts WHERE id=? AND deleted=0 AND username IS NOT NULL)", toID).Scan(&found); err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners WHERE bot_id=?)", toID).Scan(&found); err != nil {
		return err
	}
	if found {
		return ErrOwnerIsBot
	}
	if _, err = tx.Exec("UPDATE bot_owners SET offered_to=?, offered_ns=? WHERE bot_id=? AND owner_id=?", toID, time.Now().UnixNano(), botID, ownerID); err != nil {
		return err
	}
	return tx.Commit()
}

// CancelBotOffer withdraws the owner's offer. It reports whether a valid offer was there.
func (s *Store) CancelBotOffer(botID, ownerID string) (bool, error) {
	_, offers := botCutoffs()
	result, err := s.DB.Exec("UPDATE bot_owners SET offered_to=NULL, offered_ns=0 WHERE bot_id=? AND owner_id=? AND offered_to IS NOT NULL AND offered_ns>?", botID, ownerID, offers)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// BotOffersFor lists the bots that have a valid offer to the account, by name.
func (s *Store) BotOffersFor(ctx context.Context, accountID string) ([]Bot, error) {
	return s.queryBots(ctx, "t.id=?", 0, accountID)
}

// AcceptBotOffer moves a bot to the account it was offered to and returns the former owner's
// username. The offer, the bot's password, profile and sign-ins stay as they are.
func (s *Store) AcceptBotOffer(botID, toID string) (formerOwner string, err error) {
	_, offers := botCutoffs()
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT o.username FROM bot_owners b
		JOIN accounts a ON a.id=b.bot_id AND a.deleted=0
		JOIN accounts o ON o.id=b.owner_id AND o.deleted=0
		JOIN accounts t ON t.id=b.offered_to AND t.deleted=0
		WHERE b.bot_id=? AND b.offered_to=? AND b.offered_ns>?`, botID, toID, offers).Scan(&formerOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	var found bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bot_owners WHERE bot_id=?)", toID).Scan(&found); err != nil {
		return "", err
	}
	if found {
		return "", ErrOwnerIsBot
	}
	if err = botLimit(tx, toID); err != nil {
		return "", err
	}
	now := time.Now().UnixNano()
	if _, err = tx.Exec("UPDATE bot_owners SET owner_id=?, source=?, granted_by=?, granted_ns=?, offered_to=NULL, offered_ns=0 WHERE bot_id=?", toID, BotOwnerFromHandover, formerOwner, now, botID); err != nil {
		return "", err
	}
	if _, err = tx.Exec("UPDATE accounts SET last_seen_ns=? WHERE id=?", now, botID); err != nil {
		return "", err
	}
	return formerOwner, tx.Commit()
}

// DeclineBotOffer clears a valid offer of the bot to the account. It reports whether one was there.
func (s *Store) DeclineBotOffer(botID, toID string) (bool, error) {
	_, offers := botCutoffs()
	result, err := s.DB.Exec("UPDATE bot_owners SET offered_to=NULL, offered_ns=0 WHERE bot_id=? AND offered_to=? AND offered_ns>?", botID, toID, offers)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// TouchManagedBots marks every bot whose owner was seen recently as seen, so the hourly
// clean-up never deletes a bot that someone still manages. A bot whose owner is also unseen
// for the whole retention period expires with the owner.
func (s *Store) TouchManagedBots() error {
	now := time.Now()
	_, err := s.DB.Exec(`UPDATE accounts SET last_seen_ns=? WHERE deleted=0 AND id IN (
		SELECT b.bot_id FROM bot_owners b JOIN accounts o ON o.id=b.owner_id AND o.deleted=0 AND o.last_seen_ns>?)`,
		now.UnixNano(), now.Add(-AccountRetention).UnixNano())
	return err
}

// BotEvents returns the audit rows about one bot, newest first.
func (s *Store) BotEvents(ctx context.Context, botUsername string, limit int) ([]OwnerEvent, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT actor,action,target,reason,outcome,created_ns FROM owner_audit WHERE target=? AND action IN ("+botAudited+") ORDER BY created_ns DESC, id DESC LIMIT ?", botUsername, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OwnerEvent{}
	for rows.Next() {
		var e OwnerEvent
		var at int64
		if err = rows.Scan(&e.Actor, &e.Action, &e.Target, &e.Reason, &e.Outcome, &at); err != nil {
			return nil, err
		}
		e.At = time.Unix(0, at).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}
