package auth

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
)

// A passkey hand-off's secret is released only for an assertion of the hand-off's passkey,
// with user verification, from an allowed origin, for a hand-off ceremony started on the
// same session for the same hand-off.
func TestPasskeyHandoffNeedsAnAssertionOfItsPasskey(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	alice := signedUp(t, s, "alice")
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	bob := signedUp(t, s, "bob")
	key := newTestDevice(alice.Account.ID)
	keyPasskey := addTestPasskey(t, s, alice, key, "correct-horse")
	other := newTestDevice(alice.Account.ID)
	otherPasskey := addTestPasskey(t, s, alice, other, "correct-horse")
	bobKey := newTestDevice(bob.Account.ID)
	addTestPasskey(t, s, bob, bobKey, "correct-horse")
	const handoff = "AAAAAAAAAAAAAAAAAAAAAA"
	start := func() PasskeyOptions {
		t.Helper()
		o, err := s.PasskeyHandoffOptions(browser, handoff, keyPasskey.ID)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	verify := func(name string, p Principal, handoff, passkey string, o PasskeyOptions, answer []byte, want error) {
		t.Helper()
		if err := s.VerifyPasskeyHandoff(p, handoff, passkey, PasskeyAssertion{Ceremony: o.Ceremony, Credential: answer}); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
	}

	// An expired ceremony.
	o := start()
	s.pendingMu.Lock()
	c := s.ceremonies[o.Ceremony]
	c.expires = time.Now().Add(-time.Second)
	s.ceremonies[o.Ceremony] = c
	s.pendingMu.Unlock()
	verify("expired ceremony", browser, handoff, keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrCeremonyExpired)

	// A sign-in or confirmation ceremony can't release a secret.
	signIn, err := s.PasskeySignInOptions(forwarded("192.0.2.9"))
	if err != nil {
		t.Fatal(err)
	}
	verify("sign-in ceremony", browser, handoff, keyPasskey.ID, signIn, key.get(t, passkeyRP, signIn), ErrCeremonyExpired)
	confirm, err := s.PasskeyConfirmationOptions(browser)
	if err != nil {
		t.Fatal(err)
	}
	verify("confirmation ceremony", browser, handoff, keyPasskey.ID, confirm, key.get(t, passkeyRP, confirm), ErrCeremonyExpired)

	// A hand-off ceremony can't confirm or sign in.
	o = start()
	if _, err := s.ConfirmPasskey(browser, PasskeyAssertion{Ceremony: o.Ceremony, Credential: key.get(t, passkeyRP, o)}); !errors.Is(err, ErrCeremonyExpired) {
		t.Errorf("a hand-off ceremony confirmed: %v", err)
	}
	o = start()
	if _, err := s.PasskeySignIn(httptest.NewRecorder(), forwarded("192.0.2.9"), PasskeyAssertion{Ceremony: o.Ceremony, Credential: key.get(t, passkeyRP, o)}); !errors.Is(err, ErrPasskeyFailed) && !errors.Is(err, ErrCeremonyExpired) {
		t.Errorf("a hand-off ceremony signed in: %v", err)
	}

	// No user verification.
	o = start()
	key.authenticator.Options.UserNotVerified = true
	verify("no user verification", browser, handoff, keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrPasskeyRejected)
	key.authenticator.Options.UserNotVerified = false

	// Another origin or relying party.
	o = start()
	verify("wrong origin", browser, handoff, keyPasskey.ID, o, key.get(t, virtualwebauthn.RelyingParty{ID: passkeyRP.ID, Name: "IRCord", Origin: "https://evil.example.net"}, o), ErrPasskeyRejected)
	o = start()
	verify("wrong relying party", browser, handoff, keyPasskey.ID, o, key.get(t, virtualwebauthn.RelyingParty{ID: "evil.example.net", Name: "IRCord", Origin: passkeyOrigin}, o), ErrPasskeyRejected)

	// Another account's credential, also when it claims alice's user handle.
	o = start()
	verify("bob's credential", browser, handoff, keyPasskey.ID, o, bobKey.get(t, passkeyRP, o), ErrPasskeyRejected)
	o = start()
	bobKey.authenticator.Options.UserHandle = []byte(alice.Account.ID)
	verify("bob's credential with alice's handle", browser, handoff, keyPasskey.ID, o, bobKey.get(t, passkeyRP, o), ErrPasskeyRejected)

	// Another of alice's passkeys, also when the check names that passkey.
	o = start()
	verify("another passkey", browser, handoff, keyPasskey.ID, o, other.get(t, passkeyRP, o), ErrPasskeyRejected)
	o = start()
	verify("passkey switched at the check", browser, handoff, otherPasskey.ID, o, other.get(t, passkeyRP, o), ErrPasskeyRejected)

	// Another session, account or hand-off.
	o = start()
	verify("another session", alice, handoff, keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrCeremonyExpired)
	o = start()
	verify("another account", bob, handoff, keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrCeremonyExpired)
	o = start()
	verify("another hand-off", browser, "BBBBBBBBBBBBBBBBBBBBBB", keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrCeremonyExpired)

	// A valid assertion passes once; it can't be replayed, nor used for a new challenge.
	o = start()
	answer := key.get(t, passkeyRP, o)
	verify("valid", browser, handoff, keyPasskey.ID, o, answer, nil)
	verify("replayed", browser, handoff, keyPasskey.ID, o, answer, ErrCeremonyExpired)
	verify("old assertion, new challenge", browser, handoff, keyPasskey.ID, start(), answer, ErrPasskeyRejected)

	// The second passkey works for a hand-off of its own.
	o, err = s.PasskeyHandoffOptions(browser, handoff, otherPasskey.ID)
	if err != nil {
		t.Fatal(err)
	}
	verify("second passkey", browser, handoff, otherPasskey.ID, o, other.get(t, passkeyRP, o), nil)

	// A session signed out after the challenge.
	o = start()
	if err := s.Logout(httptest.NewRecorder(), browser); err != nil {
		t.Fatal(err)
	}
	verify("signed out", browser, handoff, keyPasskey.ID, o, key.get(t, passkeyRP, o), ErrSession)
}
