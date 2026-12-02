package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"ircord/backend/internal/ergo"
	"ircord/backend/internal/storage"
)

const maxCredentialRecoveryAttempts = 3

type credentialOperation struct {
	Kind, Owner, Username, Hash, Password, DisplayName, KeepSession string
	// Set only after confirmed upstream creation, before inserting the local account.
	// An existing upstream account or an ambiguous lost response never enrolls it.
	OnboardingNetworkID string `json:",omitempty"`
	// Reset marks an operator reset, so finishing it later is audited too.
	Reset bool `json:",omitempty"`
	// ResetBy is the bot owner who asked for a reset; empty for an operator reset.
	ResetBy string `json:",omitempty"`
	// Bot marks the sign-up of a bot account an owner added: no default channels, no profile setup.
	Bot bool `json:",omitempty"`
	// Keep the automatic retry budget across restarts. Foreground requests can
	// still finish the intent without restarting automatic recovery.
	RecoveryAttempts int `json:",omitempty"`
}

// The backend holds an exclusive data-directory lock. Fixed stripes serialize the
// complete credential workflow without an unbounded map of attacker-chosen names.
func (s *Service) credentialLock(username string) *sync.Mutex {
	var h uint32
	for _, b := range []byte(strings.ToLower(username)) {
		h = h*31 + uint32(b)
	}
	return &s.credentialLocks[h%uint32(len(s.credentialLocks))]
}
func (s *Service) saveOperation(op *credentialOperation) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return s.store.SaveCredentialOperation(strings.ToLower(op.Username), raw)
}
func (s *Service) loadOperation(username string) (*credentialOperation, error) {
	raw, err := s.store.CredentialOperation(strings.ToLower(username))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var op credentialOperation
	if err := json.Unmarshal(raw, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

// Every step is idempotent. The intent is committed before touching Ergo and is
// removed only after local credentials, session revocation and saved SASL agree.
func (s *Service) finishOperation(ctx context.Context, op *credentialOperation) error {
	switch op.Kind {
	case "signup":
		if s.options.Accounts != nil {
			err := s.options.Accounts.Register(ctx, op.Username, op.Password)
			if err == nil && op.OnboardingNetworkID == "" && !op.Bot && s.options.Provision != nil && s.options.OnboardingNetworkID != "" {
				op.OnboardingNetworkID = s.options.OnboardingNetworkID
				if err := s.saveOperation(op); err != nil {
					return ErrUnavailable
				}
			}
			if errors.Is(err, ergo.ErrAccountExists) {
				// A lost success response is safe to recover only after proving possession
				// of the upstream password. Never reset an existing account's password here.
				valid, checkErr := s.options.Accounts.CheckPassword(ctx, op.Username, op.Password)
				if checkErr != nil {
					return ErrNetworkUnavailable
				}
				if valid {
					err = nil
				}
			}
			if err != nil {
				if errors.Is(err, ergo.ErrAccountExists) || errors.Is(err, ergo.ErrAccountRefused) || errors.Is(err, ergo.ErrInvalidPassphrase) {
					_ = s.store.DeleteCredentialOperation(op.Username)
				}
				return accountsError(err)
			}
		}
		exists, err := s.store.AccountExistsByID(op.Owner)
		if err != nil {
			return ErrUnavailable
		}
		if !exists {
			if _, err := s.store.CreateUserWithOnboarding(op.Owner, op.Username, op.Hash, op.OnboardingNetworkID); err != nil {
				if errors.Is(err, storage.ErrUsernameTaken) {
					return ErrUsernameTaken
				}
				return ErrUnavailable
			}
		}
		if address, ok := ctx.Value(signupOriginKey{}).(string); ok && s.origins != nil {
			if err := s.origins.observe(op.Owner, address); err != nil {
				return ErrUnavailable
			}
		}
		provision := s.options.Provision
		if op.Bot {
			provision = s.options.ProvisionBot
		}
		if provision != nil {
			if err := provision(op.Owner, op.Username, op.Password); err != nil {
				return ErrUnavailable
			}
		}
		if op.DisplayName != "" && s.options.SetDisplayName != nil {
			if err := s.options.SetDisplayName(op.Owner, op.DisplayName); err != nil {
				return ErrUnavailable
			}
		}
	case "password":
		exists, err := s.store.AccountExistsByID(op.Owner)
		if err != nil {
			return ErrUnavailable
		}
		if !exists {
			return s.dropOperation(op)
		}
		if s.options.Accounts != nil {
			if err := s.options.Accounts.SetPassword(ctx, op.Username, op.Password); err != nil {
				// A definitive answer won't change on retry: drop the intent so the account
				// keeps its current password instead of staying blocked behind it forever.
				if errors.Is(err, ergo.ErrInvalidPassphrase) || errors.Is(err, ergo.ErrNotFound) || errors.Is(err, ergo.ErrRefused) {
					if dropErr := s.dropOperation(op); dropErr != nil {
						return ErrUnavailable
					}
				}
				return accountsError(err)
			}
		}
		s.mu.Lock()
		sessions, err := s.store.Sessions(op.Owner)
		if err == nil {
			err = s.store.SetPassword(op.Owner, op.Hash, op.KeepSession)
		}
		// Cut every revoked session's connections, even if the change reported an error.
		for _, session := range sessions {
			if session.ID != op.KeepSession && (err == nil || !s.store.SessionActive(op.Owner, session.ID)) {
				s.cancelSession(session.ID)
			}
		}
		s.devices.notify(op.Owner)
		s.mu.Unlock()
		if err != nil {
			return ErrUnavailable
		}
		// An operator reset also removes the account's passkeys.
		if op.Reset {
			removed, err := s.store.DeletePasskeys(op.Owner)
			if err != nil {
				return ErrUnavailable
			}
			if removed > 0 {
				slog.Info("Operator password reset removed passkeys", "target", op.Username, "passkeys", removed)
			}
		}
		if s.options.PasswordChanged != nil {
			if err := s.options.PasswordChanged(op.Owner, op.Password); err != nil {
				return ErrUnavailable
			}
		}
	default:
		return ErrUnavailable
	}
	if err := s.store.DeleteCredentialOperation(op.Username); err != nil {
		return ErrUnavailable
	}
	s.auditReset(op, ResetCompleted)
	return nil
}

// dropOperation abandons an intent that can never finish. An abandoned reset is audited.
func (s *Service) dropOperation(op *credentialOperation) error {
	if err := s.store.DeleteCredentialOperation(op.Username); err != nil {
		return err
	}
	s.auditReset(op, ResetFailed)
	return nil
}

// RecoverCredentials retries durable operations at startup and during maintenance.
// Exhausted operations remain available for explicit recovery because Ergo may have
// applied a change before a request failed.
func (s *Service) RecoverCredentials(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ops, err := s.store.CredentialOperations()
	if err != nil {
		return ErrUnavailable
	}
	var result error
	for username := range ops {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		result = errors.Join(result, s.recoverOperation(ctx, username))
	}
	return errors.Join(result, s.unregisterRetired(ctx))
}

func (s *Service) recoverOperation(ctx context.Context, username string) error {
	lock := s.credentialLock(username)
	lock.Lock()
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	op, err := s.loadOperation(username)
	if err != nil || op == nil || op.RecoveryAttempts >= maxCredentialRecoveryAttempts {
		return err
	}
	// Reserve the attempt before contacting Ergo so a process restart cannot
	// repeat an attempt whose outcome was lost or restore its retry budget.
	op.RecoveryAttempts++
	if err = s.saveOperation(op); err != nil {
		return ErrUnavailable
	}
	if err = s.finishOperation(ctx, op); err == nil {
		return nil
	}
	if op.RecoveryAttempts == maxCredentialRecoveryAttempts {
		return fmt.Errorf("automatic credential recovery stopped after %d attempts: %w", op.RecoveryAttempts, err)
	}
	return fmt.Errorf("credential recovery attempt %d of %d failed: %w", op.RecoveryAttempts, maxCredentialRecoveryAttempts, err)
}
