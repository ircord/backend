package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"ircord/backend/internal/storage"
)

const passkeyOrigin = "https://chat.example.com"

var passkeyRP = virtualwebauthn.RelyingParty{ID: "chat.example.com", Name: "IRCord", Origin: passkeyOrigin}

func passkeyService(t *testing.T, options Options) (*Service, *storage.Store) {
	t.Helper()
	options.Passkeys = &PasskeyConfig{RPID: "chat.example.com", Origins: []string{passkeyOrigin}}
	return hardeningService(t, options)
}

// testDevice is a software authenticator holding one passkey.
type testDevice struct {
	authenticator virtualwebauthn.Authenticator
	credential    virtualwebauthn.Credential
}

func newTestDevice(owner string) *testDevice {
	d := &testDevice{
		authenticator: virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(owner), BackupEligible: true}),
		credential:    virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2),
	}
	d.authenticator.AddCredential(d.credential)
	return d
}

func (d *testDevice) create(t *testing.T, rp virtualwebauthn.RelyingParty, o PasskeyOptions) json.RawMessage {
	t.Helper()
	parsed, err := virtualwebauthn.ParseAttestationOptions(string(o.Options))
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(virtualwebauthn.CreateAttestationResponse(rp, d.authenticator, d.credential, *parsed))
}

func (d *testDevice) get(t *testing.T, rp virtualwebauthn.RelyingParty, o PasskeyOptions) json.RawMessage {
	t.Helper()
	parsed, err := virtualwebauthn.ParseAssertionOptions(string(o.Options))
	if err != nil {
		t.Fatal(err)
	}
	d.credential.Counter++
	return json.RawMessage(virtualwebauthn.CreateAssertionResponse(rp, d.authenticator, d.credential, *parsed))
}

func addTestPasskey(t *testing.T, s *Service, p Principal, d *testDevice, password string) Passkey {
	t.Helper()
	o, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: password})
	if err != nil {
		t.Fatal(err)
	}
	added, err := s.AddPasskey(p, PasskeyRegistration{Ceremony: o.Ceremony, Name: "Laptop", Credential: d.create(t, passkeyRP, o)})
	if err != nil {
		t.Fatal(err)
	}
	return added
}

// passkeySignIn signs in with the device and returns the new session's principal.
func passkeySignIn(t *testing.T, s *Service, d *testDevice, rp virtualwebauthn.RelyingParty) (Principal, error) {
	t.Helper()
	o, err := s.PasskeySignInOptions(forwarded("192.0.2.9"))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if _, err := s.PasskeySignIn(w, forwarded("192.0.2.9"), PasskeyAssertion{Ceremony: o.Ceremony, Credential: d.get(t, rp, o)}); err != nil {
		return Principal{}, err
	}
	r := httptest.NewRequest("GET", "http://chat/api/v1/bootstrap", nil)
	r.AddCookie(w.Result().Cookies()[0])
	return s.Authenticate(r)
}

func signedUp(t *testing.T, s *Service, username string) Principal {
	t.Helper()
	if _, err := s.Signup(httptest.NewRecorder(), forwarded("192.0.2.1"), SignupCredentials{Username: username, Password: "correct-horse"}); err != nil {
		t.Fatal(err)
	}
	return loggedIn(t, s, forwarded("192.0.2.1"), username, "correct-horse")
}

func TestPasskeyAddsAndSignsInWithoutAUsername(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	if !s.RegistrationPolicy().Passkeys {
		t.Fatal("the registration policy doesn't offer passkeys")
	}
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	added := addTestPasskey(t, s, p, d, "correct-horse")
	if added.Name != "Laptop" || added.LastUsedAt != nil || !added.Synced {
		t.Fatalf("unexpected passkey %+v", added)
	}
	o, err := s.PasskeySignInOptions(forwarded("192.0.2.9"))
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(o.Options, &request); err != nil {
		t.Fatal(err)
	}
	if request["allowCredentials"] != nil || request["userVerification"] != "required" || request["rpId"] != "chat.example.com" {
		t.Fatalf("sign-in options name an account or skip verification: %s", o.Options)
	}
	signed, err := passkeySignIn(t, s, d, passkeyRP)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Account.ID != p.Account.ID || signed.Session.ID == p.Session.ID {
		t.Fatalf("the passkey signed in as %+v", signed)
	}
	list, err := s.Passkeys(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Passkeys) != 1 || list.Passkeys[0].LastUsedAt == nil {
		t.Fatalf("the sign-in wasn't recorded: %+v", list)
	}
	devices, err := s.Devices(p)
	if err != nil {
		t.Fatal(err)
	}
	// Sign-up, the password sign-in and the passkey sign-in.
	if len(devices.Devices) != 3 {
		t.Fatalf("the passkey sign-in isn't its own device: %d devices", len(devices.Devices))
	}
}

func TestPasskeySignInRefusesOtherOrigins(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	evil := passkeyRP
	evil.Origin = "https://evil.example.net"
	if _, err := passkeySignIn(t, s, d, evil); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("a sign-in from another origin was accepted", err)
	}
	other := passkeyRP
	other.ID = "example.net"
	if _, err := passkeySignIn(t, s, d, other); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("a passkey for another domain was accepted", err)
	}
}

func TestPasskeyCeremoniesAreUsedOnceAndExpire(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	o, err := s.PasskeySignInOptions(forwarded("192.0.2.9"))
	if err != nil {
		t.Fatal(err)
	}
	answer := d.get(t, passkeyRP, o)
	if _, err := s.PasskeySignIn(httptest.NewRecorder(), forwarded("192.0.2.9"), PasskeyAssertion{Ceremony: o.Ceremony, Credential: answer}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PasskeySignIn(httptest.NewRecorder(), forwarded("192.0.2.9"), PasskeyAssertion{Ceremony: o.Ceremony, Credential: answer}); !errors.Is(err, ErrCeremonyExpired) {
		t.Fatal("a replayed sign-in was accepted", err)
	}
	o, err = s.PasskeySignInOptions(forwarded("192.0.2.9"))
	if err != nil {
		t.Fatal(err)
	}
	s.pendingMu.Lock()
	c := s.ceremonies[o.Ceremony]
	c.expires = time.Now().Add(-time.Second)
	s.ceremonies[o.Ceremony] = c
	s.pendingMu.Unlock()
	if _, err := s.PasskeySignIn(httptest.NewRecorder(), forwarded("192.0.2.9"), PasskeyAssertion{Ceremony: o.Ceremony, Credential: d.get(t, passkeyRP, o)}); !errors.Is(err, ErrCeremonyExpired) {
		t.Fatal("an expired sign-in was accepted", err)
	}
	// Adding a passkey finishes only on the session that started it.
	second := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	reg, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: "correct-horse"})
	if err != nil {
		t.Fatal(err)
	}
	other := newTestDevice(p.Account.ID)
	if _, err := s.AddPasskey(second, PasskeyRegistration{Ceremony: reg.Ceremony, Name: "Phone", Credential: other.create(t, passkeyRP, reg)}); !errors.Is(err, ErrCeremonyExpired) {
		t.Fatal("another session finished adding the passkey", err)
	}
}

func TestPasskeyOfAnotherAccountCantSignInAsThisOne(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	alice := signedUp(t, s, "alice")
	bob := signedUp(t, s, "bob")
	addTestPasskey(t, s, alice, newTestDevice(alice.Account.ID), "correct-horse")
	bobs := newTestDevice(bob.Account.ID)
	addTestPasskey(t, s, bob, bobs, "correct-horse")
	// Bob's passkey claiming to be Alice's.
	bobs.authenticator.Options.UserHandle = []byte(alice.Account.ID)
	if _, err := passkeySignIn(t, s, bobs, passkeyRP); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("a passkey signed in to another account", err)
	}
	// Bob's passkey can't confirm for Alice.
	bobs.authenticator.Options.UserHandle = []byte(bob.Account.ID)
	o, err := s.PasskeyConfirmationOptions(alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmPasskey(alice, PasskeyAssertion{Ceremony: o.Ceremony, Credential: bobs.get(t, passkeyRP, o)}); !errors.Is(err, ErrPasskeyRejected) {
		t.Fatal("another account's passkey confirmed", err)
	}
	// A passkey that isn't registered at all.
	stranger := newTestDevice(alice.Account.ID)
	if _, err := passkeySignIn(t, s, stranger, passkeyRP); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("an unknown passkey signed in", err)
	}
}

func TestAddingAPasskeyNeedsProof(t *testing.T) {
	s, store := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	var invalid InvalidError
	if _, err := s.PasskeyRegistrationOptions(p, PasskeyProof{}); !errors.As(err, &invalid) {
		t.Fatal("a passkey could be added without proof", err)
	}
	if _, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: "wrong-password"}); !errors.Is(err, ErrWrongPassword) {
		t.Fatal("a wrong password was accepted", err)
	}
	if _, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Confirmation: "made-up"}); !errors.Is(err, ErrConfirmation) {
		t.Fatal("a made-up confirmation was accepted", err)
	}
	// An existing passkey can stand in for the password.
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	confirmed := confirmWith(t, s, p, d)
	o, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Confirmation: confirmed})
	if err != nil {
		t.Fatal(err)
	}
	var creation map[string]any
	if err := json.Unmarshal(o.Options, &creation); err != nil {
		t.Fatal(err)
	}
	if excluded, _ := creation["excludeCredentials"].([]any); len(excluded) != 1 {
		t.Fatalf("the existing passkey isn't excluded: %s", o.Options)
	}
	if _, err := s.AddPasskey(p, PasskeyRegistration{Ceremony: o.Ceremony, Name: "Laptop again", Credential: d.create(t, passkeyRP, o)}); !errors.Is(err, ErrPasskeyExists) {
		t.Fatal("the same passkey was added twice", err)
	}
	// At most MaxPasskeys.
	for i := 1; i < MaxPasskeys; i++ {
		if err := store.AddPasskey(storage.StoredPasskey{ID: random(18), Owner: p.Account.ID, Name: "Key", CredentialID: []byte(random(16)), Credential: []byte("{}")}, p.Session.ID, MaxPasskeys); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: "correct-horse"}); !errors.Is(err, ErrPasskeyLimit) {
		t.Fatal("more than the maximum passkeys could be added", err)
	}
}

func confirmWith(t *testing.T, s *Service, p Principal, d *testDevice) string {
	t.Helper()
	o, err := s.PasskeyConfirmationOptions(p)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.ConfirmPasskey(p, PasskeyAssertion{Ceremony: o.Ceremony, Credential: d.get(t, passkeyRP, o)})
	if err != nil {
		t.Fatal(err)
	}
	return c.Confirmation
}

func TestPasskeyConfirmationIsUsedOnceOnItsSession(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	second := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	confirmed := confirmWith(t, s, p, d)
	if err := s.ChangePassword(context.Background(), second, PasswordChange{Confirmation: confirmed, Password: "battery-staple"}); !errors.Is(err, ErrConfirmation) {
		t.Fatal("another session used the confirmation", err)
	}
	confirmed = confirmWith(t, s, p, d)
	if err := s.ChangePassword(context.Background(), p, PasswordChange{Confirmation: confirmed, Password: "battery-staple"}); err != nil {
		t.Fatal("a passkey confirmation couldn't set a new password", err)
	}
	if err := s.ChangePassword(context.Background(), p, PasswordChange{Confirmation: confirmed, Password: "another-staple"}); !errors.Is(err, ErrConfirmation) {
		t.Fatal("a confirmation was used twice", err)
	}
	if _, err := s.Login(httptest.NewRecorder(), forwarded("192.0.2.1"), Credentials{Username: "alice", Password: "battery-staple"}); err != nil {
		t.Fatal("the new password doesn't sign in", err)
	}
	// Changing the password leaves passkeys in place.
	if _, err := passkeySignIn(t, s, d, passkeyRP); err != nil {
		t.Fatal("the passkey stopped working after a password change", err)
	}
}

func TestRenamingAndRemovingPasskeys(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	bob := signedUp(t, s, "bob")
	d := newTestDevice(p.Account.ID)
	added := addTestPasskey(t, s, p, d, "correct-horse")
	if _, err := s.RenamePasskey(bob, added.ID, "Mine now"); !errors.Is(err, ErrPasskeyGone) {
		t.Fatal("another account renamed the passkey", err)
	}
	var invalid InvalidError
	if _, err := s.RenamePasskey(p, added.ID, "two\nlines"); !errors.As(err, &invalid) {
		t.Fatal("a two-line name was accepted", err)
	}
	renamed, err := s.RenamePasskey(p, added.ID, " Work laptop ")
	if err != nil || renamed.Name != "Work laptop" {
		t.Fatal("renaming failed", renamed, err)
	}
	if err := s.RemovePasskey(bob, added.ID); !errors.Is(err, ErrPasskeyGone) {
		t.Fatal("another account removed the passkey", err)
	}
	if err := s.RemovePasskey(p, added.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RemovePasskey(p, added.ID); !errors.Is(err, ErrPasskeyGone) {
		t.Fatal("removing twice succeeded", err)
	}
	if _, err := passkeySignIn(t, s, d, passkeyRP); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("a removed passkey signed in", err)
	}
	if _, err := s.PasskeyConfirmationOptions(p); !errors.Is(err, ErrNoPasskeys) {
		t.Fatal("confirmation offered without passkeys", err)
	}
}

func TestPasskeySignInWaitsForAPasswordChange(t *testing.T) {
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fake := &fakeErgo{accounts: map[string]string{}, retired: map[string]bool{}}
	s := New(store, Options{Registration: true, Accounts: fake, Passkeys: &PasskeyConfig{RPID: "chat.example.com", Origins: []string{passkeyOrigin}}})
	t.Cleanup(s.Close)
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	fake.down = true
	if err := s.ChangePassword(context.Background(), p, PasswordChange{Current: "correct-horse", Password: "battery-staple"}); !errors.Is(err, ErrNetworkUnavailable) {
		t.Fatal(err)
	}
	if _, err := passkeySignIn(t, s, d, passkeyRP); !errors.Is(err, ErrSignInPaused) {
		t.Fatal("a passkey signed in while the password change is pending", err)
	}
}

func TestOperatorResetRemovesPasskeys(t *testing.T) {
	s, store, _, _ := accountsService(t)
	s.webauthn, _ = newPasskeys(PasskeyConfig{RPID: "chat.example.com", Origins: []string{passkeyOrigin}})
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	addTestPasskey(t, s, p, newTestDevice(p.Account.ID), "correct-horse")
	bob := signedUp(t, s, "bob")
	addTestPasskey(t, s, bob, newTestDevice(bob.Account.ID), "correct-horse")
	result, err := s.ResetPassword(context.Background(), "alice", PasswordReset{Password: "operator-chosen"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ResetCompleted || result.PasskeysRemoved != 2 {
		t.Fatalf("unexpected reset result %+v", result)
	}
	if left, _ := store.Passkeys(p.Account.ID); len(left) != 0 {
		t.Fatal("the reset left passkeys")
	}
	if left, _ := store.Passkeys(bob.Account.ID); len(left) != 1 {
		t.Fatal("the reset removed another account's passkey")
	}
	if _, err := passkeySignIn(t, s, d, passkeyRP); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatal("a passkey signed in after the reset", err)
	}
	// A ceremony started before the reset can't add a passkey after it.
	p = loggedIn(t, s, forwarded("192.0.2.1"), "alice", "operator-chosen")
	o, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: "operator-chosen"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetPassword(context.Background(), "alice", PasswordReset{Password: "operator-again"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPasskey(p, PasskeyRegistration{Ceremony: o.Ceremony, Name: "Late", Credential: newTestDevice(p.Account.ID).create(t, passkeyRP, o)}); !errors.Is(err, ErrSession) {
		t.Fatal("a passkey was added after the reset signed the session out", err)
	}
}

func TestDeletingTheAccountWithAPasskeyRemovesThem(t *testing.T) {
	s, store := passkeyService(t, Options{})
	p := signedUp(t, s, "alice")
	d := newTestDevice(p.Account.ID)
	addTestPasskey(t, s, p, d, "correct-horse")
	if err := s.DeleteOwn(p, "", confirmWith(t, s, p, d)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PasskeyByCredentialID(d.credential.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("the passkey outlived its account", err)
	}
	var n int
	if err := store.DB.QueryRow("SELECT count(*) FROM passkeys").Scan(&n); err != nil || n != 0 {
		t.Fatal("passkey rows remain", n, err)
	}
}

func TestPasskeysOffWhenNotConfigured(t *testing.T) {
	s, _ := hardeningService(t, Options{})
	if s.RegistrationPolicy().Passkeys {
		t.Fatal("passkeys offered without configuration")
	}
	if _, err := s.PasskeySignInOptions(forwarded("192.0.2.9")); !errors.Is(err, ErrPasskeysOff) {
		t.Fatal(err)
	}
	p := signedUp(t, s, "alice")
	if _, err := s.PasskeyRegistrationOptions(p, PasskeyProof{Password: "correct-horse"}); !errors.Is(err, ErrPasskeysOff) {
		t.Fatal(err)
	}
}

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestDesktopHandoffSignsInOnceWithTheSecret(t *testing.T) {
	s, _ := hardeningService(t, Options{})
	p := signedUp(t, s, "alice")
	verifier := strings.Repeat("v", 43)
	var invalid InvalidError
	if _, err := s.StartHandoff(p, HandoffStart{Challenge: strings.Repeat("A", 43) + "="}); !errors.As(err, &invalid) {
		t.Fatal("a malformed challenge was accepted", err)
	}
	code, err := s.StartHandoff(p, HandoffStart{Challenge: challengeFor(verifier)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExchangeHandoff(httptest.NewRecorder(), forwarded("192.0.2.5"), HandoffExchange{Code: code.Code, Verifier: strings.Repeat("w", 43)}); !errors.Is(err, ErrHandoffFailed) {
		t.Fatal("the wrong secret was accepted", err)
	}
	if _, err := s.ExchangeHandoff(httptest.NewRecorder(), forwarded("192.0.2.5"), HandoffExchange{Code: code.Code, Verifier: verifier}); !errors.Is(err, ErrHandoffFailed) {
		t.Fatal("a code survived a wrong secret", err)
	}
	code, err = s.StartHandoff(p, HandoffStart{Challenge: challengeFor(verifier)})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	result, err := s.ExchangeHandoff(w, forwarded("192.0.2.5"), HandoffExchange{Code: code.Code, Verifier: verifier})
	if err != nil || result.Account.ID != p.Account.ID {
		t.Fatal("the hand-off didn't sign in", result, err)
	}
	r := httptest.NewRequest("GET", "http://chat/api/v1/bootstrap", nil)
	r.AddCookie(w.Result().Cookies()[0])
	app, err := s.Authenticate(r)
	if err != nil || app.Session.ID == p.Session.ID {
		t.Fatal("the app didn't get a session of its own", err)
	}
	if _, err := s.ExchangeHandoff(httptest.NewRecorder(), forwarded("192.0.2.5"), HandoffExchange{Code: code.Code, Verifier: verifier}); !errors.Is(err, ErrHandoffFailed) {
		t.Fatal("a code was used twice", err)
	}
	// A code from a browser that has since signed out is refused.
	code, err = s.StartHandoff(p, HandoffStart{Challenge: challengeFor(verifier)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(p.Account.ID, p.Session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExchangeHandoff(httptest.NewRecorder(), forwarded("192.0.2.5"), HandoffExchange{Code: code.Code, Verifier: verifier}); !errors.Is(err, ErrHandoffFailed) {
		t.Fatal("a signed-out browser's code was accepted", err)
	}
}
