package auth

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"ircord/backend/internal/storage"
)

// ErrNoAccount means an operator named a username that has no live IRCord account.
var ErrNoAccount = errors.New("no IRCord account has that username")

// Operator password reset outcomes, as recorded in the audit log and returned to the operator.
const (
	ResetCompleted = "completed"
	ResetPending   = "pending"
	ResetFailed    = "failed"
)

const resetRecoveryDetail = " The backend makes up to three automatic attempts."

// PasswordReset is an operator's new password for an existing account. Its length is checked
// by PasswordProblem rather than the schema, so a rejection is readable and audited; the
// request body limit bounds it.
type PasswordReset struct {
	Password string `json:"password" minLength:"1" writeOnly:"true"`
}

// PasswordResetResult reports an operator reset. It never contains credential material.
type PasswordResetResult struct {
	Username        string `json:"username" doc:"The account's username, as stored."`
	Status          string `json:"status" enum:"completed,pending" doc:"A completed reset updates the password in IRCord, the associated IRC server, and the saved IRC login. A pending reset gets up to three automatic attempts. Sign-in stays blocked until the reset finishes."`
	SessionsRevoked int    `json:"sessionsRevoked" minimum:"0" doc:"Signed-in IRCord sessions that this reset signed out."`
	PasskeysRemoved int    `json:"passkeysRemoved" minimum:"0" doc:"Passkeys of the account that this reset removed. For a pending reset whose removal failed, the backend removes them when the reset finishes and logs the count."`
	Associated      bool   `json:"associated" doc:"Whether the account also has an account on the associated IRC server that the reset changes."`
	Detail          string `json:"detail,omitempty" doc:"Why a reset is still pending."`
}

// ResetPassword sets a new password for an existing account without its current password.
// It reuses the durable password operation: the intent is saved encrypted first, then the
// associated IRC server, the local hash and the saved IRC login are brought to the new value.
// Every session is signed out and the account's passkeys are removed before any upstream
// call, so prior sessions and passkeys end even when the rest has to be retried. Finishing
// the saved intent removes the passkeys again, which covers a removal that failed here and
// logs what it removed. A reset that can't finish yet is reported as pending, never completed.
func (s *Service) ResetPassword(ctx context.Context, username string, in PasswordReset) (PasswordResetResult, error) {
	username = strings.TrimSpace(username)
	if reason := PasswordProblem(in.Password); reason != "" {
		s.audit(username, ResetFailed)
		return PasswordResetResult{}, InvalidError{reason}
	}
	lock := s.credentialLock(username)
	lock.Lock()
	defer lock.Unlock()
	pending, err := s.loadOperation(username)
	if err != nil {
		s.audit(username, ResetFailed)
		return PasswordResetResult{}, ErrUnavailable
	}
	// A pending password change is superseded: the reset rewrites the same idempotent intent.
	// An unfinished signup has to finish first, because the account may not exist yet.
	if pending != nil && pending.Kind != "password" {
		if err := s.finishOperation(ctx, pending); err != nil {
			s.audit(username, ResetFailed)
			return PasswordResetResult{}, err
		}
	}
	account, _, err := s.store.AccountByUsername(username)
	if errors.Is(err, storage.ErrNotFound) {
		s.audit(username, ResetFailed)
		return PasswordResetResult{}, ErrNoAccount
	} else if err != nil {
		s.audit(username, ResetFailed)
		return PasswordResetResult{}, ErrUnavailable
	}
	hash, err := hashPassword(in.Password)
	if err != nil {
		s.audit(account.Username, ResetFailed)
		return PasswordResetResult{}, ErrUnavailable
	}
	op := &credentialOperation{Kind: "password", Owner: account.ID, Username: account.Username, Hash: hash, Password: in.Password, Reset: true}
	if err := s.saveOperation(op); err != nil {
		s.audit(account.Username, ResetFailed)
		return PasswordResetResult{}, ErrUnavailable
	}
	result := PasswordResetResult{Username: account.Username, Status: ResetCompleted, Associated: s.options.Accounts != nil}
	result.SessionsRevoked, err = s.revokeAll(account.ID)
	// Passkeys go after the sessions: a passkey is only added on a signed-in session, so
	// none can be added once this runs. A passkey an intruder added doesn't survive the reset.
	removed, passkeyErr := s.store.DeletePasskeys(account.ID)
	result.PasskeysRemoved = removed
	if err != nil || passkeyErr != nil {
		// The saved intent still revokes every session and removes the passkeys when it finishes.
		result.Status, result.Detail = ResetPending, "Signing out existing sessions failed."+resetRecoveryDetail
		if err == nil {
			result.Detail = "Removing the account’s passkeys failed." + resetRecoveryDetail
		}
		s.audit(account.Username, ResetPending)
		return result, nil
	}
	if removed > 0 {
		slog.Info("Operator password reset removed passkeys", "target", account.Username, "passkeys", removed)
	}
	// finishOperation audits completion, and dropping an intent that can never finish.
	err = s.finishOperation(ctx, op)
	var invalid InvalidError
	switch {
	case err == nil:
		return result, nil
	case errors.As(err, &invalid), errors.Is(err, ErrNoUpstreamAccount), errors.Is(err, ErrUpstreamRefused):
		// The associated server gave a definitive answer and the intent was dropped: the
		// account keeps its current password.
		return PasswordResetResult{}, err
	case errors.Is(err, ErrNetworkUnavailable):
		result.Detail = "The associated IRC server couldn’t be reached." + resetRecoveryDetail
	default:
		result.Detail = "Saving the new password didn’t finish." + resetRecoveryDetail
	}
	result.Status = ResetPending
	s.audit(account.Username, ResetPending)
	return result, nil
}

// revokeAll signs out every session of an account and closes its live connections.
func (s *Service) revokeAll(owner string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions, err := s.store.Sessions(owner)
	if err != nil {
		return 0, err
	}
	revoked := 0
	defer s.devices.notify(owner)
	for _, session := range sessions {
		if !session.Revoked {
			if err := s.store.RevokeSession(owner, session.ID); err != nil {
				// Never leave a revoked session's connections open, whatever was reported.
				if !s.store.SessionActive(owner, session.ID) {
					s.cancelSession(session.ID)
					s.sessionEnded(owner, session.ID)
				}
				return revoked, err
			}
			revoked++
		}
		s.cancelSession(session.ID)
		s.sessionEnded(owner, session.ID)
	}
	return revoked, nil
}

// auditReset records how a reset ended: an operator's in the operator log, a bot owner's in
// the owner log under the owner's name. It never records credentials.
func (s *Service) auditReset(op *credentialOperation, outcome string) {
	if !op.Reset {
		return
	}
	if op.ResetBy == "" {
		s.audit(op.Username, outcome)
		return
	}
	slog.Info("Bot password change", "actor", op.ResetBy, "target", op.Username, "outcome", outcome)
	if err := s.store.RecordOwnerEvent(storage.OwnerEvent{Actor: op.ResetBy, Action: "bot-password", Target: op.Username, Outcome: outcome}); err != nil {
		slog.Error("Recording a bot audit event failed", "action", "bot-password", "error", err)
	}
}

// audit records an operator reset's target, time and outcome. It never records credentials.
func (s *Service) audit(target, outcome string) {
	slog.Info("Operator password reset", "target", target, "outcome", outcome)
	if err := s.store.RecordAdminEvent("password-reset", target, outcome); err != nil {
		slog.Error("Recording an operator audit event failed", "action", "password-reset", "error", err)
	}
}
