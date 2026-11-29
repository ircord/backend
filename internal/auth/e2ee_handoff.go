package auth

import (
	"encoding/json"
	"log/slog"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Turning a passkey on from a desktop app (ircord/issues#236). The app makes a hand-off for
// one of the account's passkeys; the browser page releases its secret only with an
// assertion of that passkey, made for a challenge issued for that hand-off on the page's
// own session.

const ceremonyHandoff = "e2ee-handoff"

// passkeyHandoffUser returns the account as WebAuthn sees it, with only the given passkey,
// so the options allow no other credential and an assertion of another one is refused.
func (s *Service) passkeyHandoffUser(p Principal, passkey string) (passkeyUser, error) {
	stored, err := s.store.Passkeys(p.Account.ID)
	if err != nil {
		return passkeyUser{}, ErrUnavailable
	}
	for _, v := range stored {
		if v.ID != passkey {
			continue
		}
		var credential webauthn.Credential
		if err := json.Unmarshal(v.Credential, &credential); err != nil {
			return passkeyUser{}, ErrUnavailable
		}
		return passkeyUser{account: p.Account, credentials: []webauthn.Credential{credential}}, nil
	}
	return passkeyUser{}, ErrPasskeyGone
}

// PasskeyHandoffOptions starts an assertion of one of the account's passkeys for a passkey
// hand-off. The ceremony is valid once, for five minutes, on this session and for this
// hand-off only.
func (s *Service) PasskeyHandoffOptions(p Principal, handoff, passkey string) (PasskeyOptions, error) {
	if s.webauthn == nil {
		return PasskeyOptions{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return PasskeyOptions{}, ErrSession
	}
	if err := s.allowCeremony(p.Account.ID); err != nil {
		return PasskeyOptions{}, err
	}
	user, err := s.passkeyHandoffUser(p, passkey)
	if err != nil {
		return PasskeyOptions{}, err
	}
	assertion, data, err := s.webauthn.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return PasskeyOptions{}, ErrUnavailable
	}
	raw, err := options(assertion.Response)
	if err != nil {
		return PasskeyOptions{}, err
	}
	return PasskeyOptions{Ceremony: s.putCeremony(ceremony{purpose: ceremonyHandoff, owner: p.Account.ID, session: p.Session.ID, handoff: handoff, data: *data}), Options: raw}, nil
}

// VerifyPasskeyHandoff checks an assertion of the hand-off's passkey for a ceremony
// PasskeyHandoffOptions started for the same hand-off on this session. The ceremony is
// used whatever the outcome, so a replayed assertion is refused.
func (s *Service) VerifyPasskeyHandoff(p Principal, handoff, passkey string, in PasskeyAssertion) error {
	if s.webauthn == nil {
		return ErrPasskeysOff
	}
	c, err := s.takeCeremony(in.Ceremony, ceremonyHandoff, p)
	if err != nil {
		return err
	}
	if c.handoff != handoff {
		return ErrCeremonyExpired
	}
	if !s.SessionActive(p) {
		return ErrSession
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil {
		return ErrPasskeyRejected
	}
	user, err := s.passkeyHandoffUser(p, passkey)
	if err != nil {
		return err
	}
	credential, err := s.webauthn.ValidateLogin(user, c.data, parsed)
	if err != nil {
		slog.Info("Passkey hand-off assertion failed", "account", p.Account.ID)
		return ErrPasskeyRejected
	}
	stored, err := s.store.Passkeys(p.Account.ID)
	if err != nil {
		return ErrUnavailable
	}
	for _, v := range stored {
		if v.ID == passkey {
			return s.recordUse(v, credential)
		}
	}
	return ErrPasskeyGone
}
