package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"ircord/backend/internal/storage"
)

// A desktop app signs in through the system browser. It makes a random secret, opens a page
// of this server with the secret's SHA-256 (the challenge), and listens on a loopback port.
// The page, signed in with a passkey or a password, asks for a one-time code tied to that
// challenge and hands it to the app, which trades the code and the secret for a session of
// its own. The code is valid once, for one minute, and only while the browser's session is
// still signed in.
const handoffLifetime = time.Minute

var ErrHandoffFailed = errors.New("that sign-in from the browser expired or was already used; try again from the app")

// HandoffStart asks for a code that signs the desktop app in.
type HandoffStart struct {
	Challenge string `json:"challenge" minLength:"43" maxLength:"43" pattern:"^[A-Za-z0-9_-]{43}$" doc:"The desktop app's challenge: the SHA-256 of its secret, base64url-encoded without padding."`
}

// HandoffCode is the one-time code the browser page gives the desktop app.
type HandoffCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// HandoffExchange trades a code and the app's secret for a session.
type HandoffExchange struct {
	Code     string `json:"code" minLength:"1" maxLength:"64"`
	Verifier string `json:"verifier" minLength:"43" maxLength:"128" pattern:"^[A-Za-z0-9._~-]+$" writeOnly:"true" doc:"The desktop app's secret, whose SHA-256 was the challenge."`
}

type handoff struct {
	owner, session, challenge string
	expires                   time.Time
}

func (h handoff) expiry() time.Time { return h.expires }

// StartHandoff issues a one-time code that signs a desktop app in to the account of the
// signed-in browser.
func (s *Service) StartHandoff(p Principal, in HandoffStart) (HandoffCode, error) {
	if !s.SessionActive(p) {
		return HandoffCode{}, ErrSession
	}
	if raw, err := base64.RawURLEncoding.DecodeString(in.Challenge); err != nil || len(raw) != sha256.Size {
		return HandoffCode{}, InvalidError{"The desktop app's challenge isn't a SHA-256 value."}
	}
	code := random(24)
	expires := time.Now().Add(handoffLifetime)
	s.pendingMu.Lock()
	putPending(s.handoffs, code, handoff{owner: p.Account.ID, session: p.Session.ID, challenge: in.Challenge, expires: expires})
	s.pendingMu.Unlock()
	return HandoffCode{Code: code, ExpiresAt: expires.UTC()}, nil
}

// ExchangeHandoff signs the desktop app in. The new session is a device of its own.
func (s *Service) ExchangeHandoff(w http.ResponseWriter, r *http.Request, in HandoffExchange) (LoginResult, error) {
	if !s.limit(r) {
		return LoginResult{}, ErrLimited
	}
	s.pendingMu.Lock()
	h, ok := takePending(s.handoffs, in.Code)
	s.pendingMu.Unlock()
	sum := sha256.Sum256([]byte(in.Verifier))
	if !ok || subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(h.challenge)) != 1 {
		slog.Info("Desktop sign-in from the browser failed", "client", s.logClient(s.clientIP(r)))
		return LoginResult{}, ErrHandoffFailed
	}
	if !s.store.SessionActive(h.owner, h.session) {
		return LoginResult{}, ErrHandoffFailed
	}
	account, hash, err := s.store.AccountByID(h.owner)
	if errors.Is(err, storage.ErrNotFound) {
		return LoginResult{}, ErrHandoffFailed
	} else if err != nil {
		return LoginResult{}, ErrUnavailable
	}
	lock := s.credentialLock(account.Username)
	lock.Lock()
	defer lock.Unlock()
	if op, err := s.loadOperation(account.Username); err != nil {
		return LoginResult{}, ErrUnavailable
	} else if op != nil {
		return LoginResult{}, ErrSignInPaused
	}
	if err = s.store.Touch(account.ID); err != nil {
		return LoginResult{}, ErrUnavailable
	}
	account.LastSeenAt = time.Now().UTC()
	account.ExpiresAt = account.LastSeenAt.Add(storage.AccountRetention)
	result := LoginResult{account}
	return result, s.startSession(w, r, result, hash)
}
