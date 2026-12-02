package auth

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"ircord/backend/internal/storage"
)

var ErrBotProof = errors.New("that username and password don’t match")
var ErrBotCreation = errors.New("only a server owner can add a bot that has no account here yet")

// BotLink is what an account gives to manage a bot: the bot's username and password.
type BotLink struct {
	Username string `json:"username" minLength:"1" maxLength:"64"`
	Password string `json:"password" minLength:"1" maxLength:"256" writeOnly:"true" doc:"The bot account's current password."`
}

// BotPasswordChange is a new password for a bot, with the owner's own proof of identity.
type BotPasswordChange struct {
	Current      string `json:"current,omitempty" maxLength:"256" writeOnly:"true" doc:"Your own current password. Needed unless confirmation is given."`
	Confirmation string `json:"confirmation,omitempty" maxLength:"64" writeOnly:"true" doc:"A passkey confirmation from POST /api/v1/auth/passkeys/confirmation, or one a desktop app collected from a browser for the bot-password action, in place of your password."`
	Password     string `json:"password" minLength:"1" maxLength:"256" writeOnly:"true" doc:"The bot's new password."`
}

// ClaimBot checks that the signed-in account knows a bot's password and returns the bot's
// account. When no account has the name and mayCreate is set, it creates the account on the
// associated IRC server and here, without the default channels or profile setup. The caller
// links the owner afterwards. Every try, right or wrong, counts against the account's limit.
func (s *Service) ClaimBot(ctx context.Context, actor Principal, in BotLink, mayCreate bool) (account storage.Account, created bool, err error) {
	if !s.store.SessionActive(actor.Account.ID, actor.Session.ID) {
		return account, false, ErrSession
	}
	if !s.allow("bot-link "+actor.Account.ID, passwordAttempts, passwordCheckWindow) {
		slog.Warn("Bot link checks limited", "account", actor.Account.ID)
		return account, false, ErrLimited
	}
	username := strings.TrimSpace(in.Username)
	if strings.EqualFold(username, actor.Account.Username) {
		return account, false, InvalidError{"You can’t add your own account as a bot."}
	}
	lock := s.credentialLock(username)
	lock.Lock()
	defer lock.Unlock()
	if op, err := s.loadOperation(username); err != nil {
		return account, false, ErrUnavailable
	} else if op != nil {
		// A paused operation can be retried by proving its intended password.
		if (op.Kind == "signup" || op.RecoveryAttempts >= maxCredentialRecoveryAttempts) && !verifyPassword(in.Password, op.Hash) {
			return account, false, ErrBotProof
		}
		if err := s.finishOperation(ctx, op); err != nil {
			return account, false, err
		}
	}
	account, hash, err := s.store.AccountByUsername(username)
	switch {
	case err == nil:
		if !verifyPassword(in.Password, hash) {
			slog.Info("Bot password check failed", "account", actor.Account.ID)
			return storage.Account{}, false, ErrBotProof
		}
		return account, false, nil
	case !errors.Is(err, storage.ErrNotFound):
		return storage.Account{}, false, ErrUnavailable
	}
	if !mayCreate {
		return storage.Account{}, false, ErrBotCreation
	}
	if reason := UsernameProblem(username); reason != "" {
		return storage.Account{}, false, InvalidError{reason}
	}
	if reason := PasswordProblem(in.Password); reason != "" {
		return storage.Account{}, false, InvalidError{reason}
	}
	if taken, err := s.store.UsernameTaken(username); err != nil {
		return storage.Account{}, false, ErrUnavailable
	} else if taken {
		return storage.Account{}, false, ErrUsernameTaken
	}
	next, err := hashPassword(in.Password)
	if err != nil {
		return storage.Account{}, false, ErrUnavailable
	}
	op := &credentialOperation{Kind: "signup", Owner: random(24), Username: username, Hash: next, Password: in.Password, Bot: true}
	if err := s.saveOperation(op); err != nil {
		return storage.Account{}, false, ErrUnavailable
	}
	// An account the IRC server already has with another password is ErrUsernameTaken.
	if err := s.finishOperation(ctx, op); err != nil {
		return storage.Account{}, false, err
	}
	account, _, err = s.store.AccountByUsername(username)
	if err != nil {
		return storage.Account{}, false, ErrUnavailable
	}
	return account, true, nil
}

// Prove checks a signed-in account's own password or passkey confirmation for an action on a
// bot it manages.
func (s *Service) Prove(actor Principal, password, confirmation, action string) error {
	if !s.SessionActive(actor) {
		return ErrSession
	}
	return s.prove(actor, password, confirmation, action)
}

// SetBotPassword sets a new password for a bot, for the account that manages it. The bot is
// signed out everywhere and loses its passkeys, as in an operator reset, and the change is
// recorded in the owner log under the owner's name. It reuses the durable password operation.
func (s *Service) SetBotPassword(ctx context.Context, actor Principal, bot storage.Bot, in BotPasswordChange) (PasswordResetResult, error) {
	if err := s.Prove(actor, in.Current, in.Confirmation, ConfirmActionBotPassword); err != nil {
		return PasswordResetResult{}, err
	}
	if reason := PasswordProblem(in.Password); reason != "" {
		return PasswordResetResult{}, InvalidError{reason}
	}
	// failed records an attempt that ended before it saved anything to retry.
	failed := func() {
		s.auditReset(&credentialOperation{Username: bot.Username, Reset: true, ResetBy: actor.Account.Username}, ResetFailed)
	}
	lock := s.credentialLock(bot.Username)
	lock.Lock()
	defer lock.Unlock()
	pending, err := s.loadOperation(bot.Username)
	if err != nil {
		failed()
		return PasswordResetResult{}, ErrUnavailable
	}
	// A pending password change is superseded: the new one rewrites the same idempotent intent.
	// An unfinished signup has to finish first, because the account may not exist yet.
	if pending != nil && pending.Kind != "password" {
		if err := s.finishOperation(ctx, pending); err != nil {
			failed()
			return PasswordResetResult{}, err
		}
	}
	hash, err := hashPassword(in.Password)
	if err != nil {
		failed()
		return PasswordResetResult{}, ErrUnavailable
	}
	op := &credentialOperation{Kind: "password", Owner: bot.ID, Username: bot.Username, Hash: hash, Password: in.Password, Reset: true, ResetBy: actor.Account.Username}
	if err := s.saveOperation(op); err != nil {
		failed()
		return PasswordResetResult{}, ErrUnavailable
	}
	result := PasswordResetResult{Username: bot.Username, Status: ResetCompleted, Associated: s.options.Accounts != nil}
	result.SessionsRevoked, err = s.revokeAll(bot.ID)
	// Passkeys go after the sessions: a passkey is only added on a signed-in session, so none
	// can be added once this runs.
	removed, passkeyErr := s.store.DeletePasskeys(bot.ID)
	result.PasskeysRemoved = removed
	if err != nil || passkeyErr != nil {
		// The saved intent still revokes every session and removes the passkeys when it finishes.
		result.Status, result.Detail = ResetPending, "Signing out existing sessions failed."+resetRecoveryDetail
		if err == nil {
			result.Detail = "Removing the account’s passkeys failed." + resetRecoveryDetail
		}
		s.auditReset(op, ResetPending)
		return result, nil
	}
	if removed > 0 {
		slog.Info("Bot password change removed passkeys", "target", bot.Username, "passkeys", removed)
	}
	// finishOperation audits completion, and dropping an intent that can never finish.
	err = s.finishOperation(ctx, op)
	var invalid InvalidError
	switch {
	case err == nil:
		return result, nil
	case errors.As(err, &invalid), errors.Is(err, ErrNoUpstreamAccount), errors.Is(err, ErrUpstreamRefused):
		// The associated server gave a definitive answer and the intent was dropped: the bot
		// keeps its current password.
		return PasswordResetResult{}, err
	case errors.Is(err, ErrNetworkUnavailable):
		result.Detail = "The associated IRC server couldn’t be reached." + resetRecoveryDetail
	default:
		result.Detail = "Saving the new password didn’t finish." + resetRecoveryDetail
	}
	result.Status = ResetPending
	s.auditReset(op, ResetPending)
	return result, nil
}

// DeleteBot deletes a bot account for the account that manages it, after that account's own
// password or passkey confirmation.
func (s *Service) DeleteBot(actor Principal, bot storage.Bot, proof PasskeyProof) error {
	if err := s.Prove(actor, proof.Password, proof.Confirmation, ConfirmActionBotDelete); err != nil {
		return err
	}
	if err := s.Delete(bot.ID); err != nil {
		// Once the account is marked deleted, it is gone for everyone; the clean-up finishes
		// removing it, so the deletion succeeded.
		if exists, existsErr := s.store.AccountExistsByID(bot.ID); existsErr == nil && !exists {
			slog.Error("Deleting a bot did not finish; cleanup will retry", "account", bot.ID, "error", err)
			return nil
		}
		slog.Error("Deleting a bot failed", "account", bot.ID, "error", err)
		return ErrUnavailable
	}
	return nil
}

// ReleaseBot turns a former bot's connections off when it isn't signed in anywhere.
func (s *Service) ReleaseBot(bot string) { s.signedOut(bot) }
