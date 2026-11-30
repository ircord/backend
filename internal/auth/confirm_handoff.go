package auth

import (
	"errors"
	"log/slog"
	"time"
)

// Confirming with a passkey from a desktop app. The app can't run WebAuthn itself, and a
// confirmation the browser makes belongs to the browser's session. So the app starts a
// confirmation hand-off on its own session and opens a browser page with the hand-off's ID.
// The page, signed in to the same account, confirms with a passkey as usual and spends that
// confirmation to complete the hand-off. The app then collects a confirmation of its own,
// valid once, for five minutes, on the app's session.
//
// The app names the action when it starts the hand-off, and the page learns it from the
// server when it completes the hand-off, so the words the person agrees to are the server's,
// not the app's. The collected confirmation stands in for the current password only for that
// action: changing the password, or deleting the account.
const (
	confirmHandoffLifetime    = 5 * time.Minute
	confirmHandoffsPerAccount = 8
)

// Actions a desktop app can ask a browser to confirm with a passkey.
const (
	ConfirmActionPassword      = "password"
	ConfirmActionDeleteAccount = "delete-account"
)

var (
	ErrConfirmHandoffGone    = errors.New("that passkey confirmation from the browser expired or was already used; start again from the app")
	ErrConfirmHandoffPending = errors.New("the passkey confirmation hasn’t been made in the browser yet")
	ErrConfirmHandoffLimit   = errors.New("too many passkey confirmations are waiting for the browser; wait a few minutes, then try again")
	ErrConfirmationAction    = errors.New("that passkey confirmation from the browser was made for something else; start again from the app")
)

// ConfirmHandoffStart names what the desktop app will use the confirmation for.
type ConfirmHandoffStart struct {
	Action string `json:"action" enum:"password,delete-account" doc:"password: the confirmation can only change the password. delete-account: it can only delete the account. The browser page shows the person this action."`
}

// ConfirmHandoff is a hand-off the desktop app started. Give its ID to the browser page.
type ConfirmHandoff struct {
	ID        string    `json:"id" doc:"Give this to the browser page. It completes the hand-off only for the same account, and only this session can collect the result."`
	ExpiresAt time.Time `json:"expiresAt" doc:"After this the hand-off can no longer be completed or collected."`
}

// ConfirmHandoffCompletion completes a hand-off with a confirmation made in the browser.
type ConfirmHandoffCompletion struct {
	Confirmation string `json:"confirmation" minLength:"1" maxLength:"64" writeOnly:"true" doc:"A confirmation from POST /api/v1/auth/passkeys/confirmation, made on this session. It is spent."`
}

// ConfirmHandoffCompleted tells the browser page what it confirmed.
type ConfirmHandoffCompleted struct {
	Action string `json:"action" enum:"password,delete-account" doc:"The action the app named when it started the hand-off. The app's confirmation works only for this action."`
}

type confirmHandoff struct {
	owner, session, action string
	confirmed              bool
	expires                time.Time
}

func (h confirmHandoff) expiry() time.Time { return h.expires }

// StartConfirmHandoff starts a confirmation hand-off on the desktop app's session for one
// action. The account must have a passkey.
func (s *Service) StartConfirmHandoff(p Principal, in ConfirmHandoffStart) (ConfirmHandoff, error) {
	if in.Action != ConfirmActionPassword && in.Action != ConfirmActionDeleteAccount {
		return ConfirmHandoff{}, InvalidError{"Choose what the passkey confirmation is for: password or delete-account."}
	}
	if s.webauthn == nil {
		return ConfirmHandoff{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return ConfirmHandoff{}, ErrSession
	}
	if err := s.allowCeremony(p.Account.ID); err != nil {
		return ConfirmHandoff{}, err
	}
	stored, err := s.store.Passkeys(p.Account.ID)
	if err != nil {
		return ConfirmHandoff{}, ErrUnavailable
	}
	if len(stored) == 0 {
		return ConfirmHandoff{}, ErrNoPasskeys
	}
	id := random(24)
	now := time.Now()
	expires := now.Add(confirmHandoffLifetime)
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	pending := 0
	for _, h := range s.confirmHandoffs {
		if h.owner == p.Account.ID && !now.After(h.expires) {
			pending++
		}
	}
	if pending >= confirmHandoffsPerAccount {
		slog.Warn("Passkey confirmation hand-offs limited", "account", p.Account.ID)
		return ConfirmHandoff{}, ErrConfirmHandoffLimit
	}
	putPending(s.confirmHandoffs, id, confirmHandoff{owner: p.Account.ID, session: p.Session.ID, action: in.Action, expires: expires})
	return ConfirmHandoff{ID: id, ExpiresAt: expires.UTC()}, nil
}

// CompleteConfirmHandoff completes one of the account's hand-offs from the browser by
// spending a confirmation made on the browser's session, which must not be the session that
// started the hand-off. It returns the hand-off's action. A hand-off is completed once. A
// refused confirmation leaves the hand-off, and a missing hand-off leaves the confirmation.
func (s *Service) CompleteConfirmHandoff(p Principal, id string, in ConfirmHandoffCompletion) (ConfirmHandoffCompleted, error) {
	if s.webauthn == nil {
		return ConfirmHandoffCompleted{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return ConfirmHandoffCompleted{}, ErrSession
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	h, ok := s.confirmHandoffs[id]
	// The session that started the hand-off can't complete it: that would let one
	// confirmation be renewed as another for as long as the session lives.
	if !ok || h.owner != p.Account.ID || h.session == p.Session.ID || h.confirmed || time.Now().After(h.expires) {
		return ConfirmHandoffCompleted{}, ErrConfirmHandoffGone
	}
	// Only a confirmation made in the browser completes a hand-off. One collected from
	// another hand-off can't, so it can't be turned into one for another action.
	c, ok := takePending(s.confirmations, in.Confirmation)
	if !ok || c.owner != p.Account.ID || c.session != p.Session.ID || c.action != "" {
		return ConfirmHandoffCompleted{}, ErrConfirmation
	}
	h.confirmed = true
	s.confirmHandoffs[id] = h
	return ConfirmHandoffCompleted{Action: h.action}, nil
}

// CollectConfirmHandoff trades a completed hand-off, on the session that started it, for a
// confirmation of that session that works only for the hand-off's action. The hand-off is
// removed, so it is collected once. While the
// browser hasn't completed it, it stays and ErrConfirmHandoffPending is returned.
func (s *Service) CollectConfirmHandoff(p Principal, id string) (PasskeyConfirmation, error) {
	if s.webauthn == nil {
		return PasskeyConfirmation{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return PasskeyConfirmation{}, ErrSession
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	h, ok := s.confirmHandoffs[id]
	if !ok || h.owner != p.Account.ID || h.session != p.Session.ID || time.Now().After(h.expires) {
		return PasskeyConfirmation{}, ErrConfirmHandoffGone
	}
	if !h.confirmed {
		return PasskeyConfirmation{}, ErrConfirmHandoffPending
	}
	delete(s.confirmHandoffs, id)
	token := random(24)
	expires := time.Now().Add(confirmationLifetime)
	putPending(s.confirmations, token, confirmation{owner: p.Account.ID, session: p.Session.ID, action: h.action, expires: expires})
	return PasskeyConfirmation{Confirmation: token, ExpiresAt: expires.UTC()}, nil
}
