package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"ircord/backend/internal/storage"
)

// PasskeyConfig turns on passkeys. RPID is the relying-party ID every passkey is bound to:
// the public host or a parent domain of it. Origins are the page origins a ceremony may
// come from.
type PasskeyConfig struct {
	RPID    string
	Origins []string
}

// Passkey limits. A ceremony (sign-in, adding a passkey, confirming with one) and a
// confirmation each last five minutes. The pending ones are kept in memory, at most
// maxPending of each kind. Sign-in ceremonies need no account, so they have a map of their
// own: anonymous requests can never push out a signed-in person's ceremony. Each account
// can start ceremoniesPerAccount signed-in ceremonies a minute.
const (
	MaxPasskeys           = 20
	maxPasskeyName        = 64
	ceremonyLifetime      = 5 * time.Minute
	confirmationLifetime  = 5 * time.Minute
	maxPending            = 10000
	passkeyOptionRequests = 120
	ceremoniesPerAccount  = 20
)

var (
	ErrPasskeysOff     = errors.New("passkeys are turned off on this server")
	ErrPasskeyFailed   = errors.New("that passkey isn’t registered here, or it couldn’t be checked")
	ErrPasskeyRejected = errors.New("that passkey couldn’t be checked; try again")
	ErrCeremonyExpired = errors.New("that passkey request expired; try again")
	ErrPasskeyLimit    = fmt.Errorf("you already have %d passkeys, the most an account can have; remove one first", MaxPasskeys)
	ErrPasskeyExists   = errors.New("that passkey is already added")
	ErrPasskeyGone     = errors.New("that passkey was already removed")
	ErrNoPasskeys      = errors.New("this account has no passkeys yet")
	ErrConfirmation    = errors.New("your passkey confirmation expired; confirm again")
	ErrSignInPaused    = errors.New("this account’s password is being changed; sign in with the new password")
)

// Passkey is one of the account's passkeys, as Account settings lists it.
type Passkey struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"When the passkey last signed in or confirmed; absent if it never has."`
	Synced     bool       `json:"synced" doc:"Whether the passkey can sync between devices, for example through a password manager."`
	Encryption bool       `json:"encryption" doc:"Whether the passkey can add devices to your encrypted chats: one of your devices stored an encryption key sealed under it. Removing the passkey removes that too."`
}
type PasskeyList struct {
	Passkeys []Passkey `json:"passkeys" nullable:"false"`
}

// PasskeyOptions starts a ceremony. Send Ceremony back with the browser's answer.
type PasskeyOptions struct {
	Ceremony string          `json:"ceremony" doc:"Identifies this request when it is finished. Valid once, for five minutes."`
	Options  json.RawMessage `json:"options" doc:"WebAuthn options in their JSON form: PublicKeyCredentialCreationOptionsJSON when adding a passkey, PublicKeyCredentialRequestOptionsJSON otherwise."`
}

// PasskeyAssertion finishes a sign-in or a confirmation.
type PasskeyAssertion struct {
	Ceremony   string          `json:"ceremony" minLength:"1" maxLength:"64"`
	Credential json.RawMessage `json:"credential" doc:"The browser's PublicKeyCredential, as its toJSON() returns it."`
}

// PasskeyRegistration finishes adding a passkey.
type PasskeyRegistration struct {
	Ceremony   string          `json:"ceremony" minLength:"1" maxLength:"64"`
	Name       string          `json:"name" minLength:"1" maxLength:"64" doc:"How the passkey appears in Account settings."`
	Credential json.RawMessage `json:"credential" doc:"The browser's PublicKeyCredential, as its toJSON() returns it."`
}

// PasskeyRename changes a passkey's name.
type PasskeyRename struct {
	Name string `json:"name" minLength:"1" maxLength:"64"`
}

// PasskeyProof is what a signed-in account proves before adding a passkey: its current
// password, or a confirmation with a passkey it already has.
type PasskeyProof struct {
	Password     string `json:"password,omitempty" maxLength:"256" writeOnly:"true" doc:"The account's current password."`
	Confirmation string `json:"confirmation,omitempty" maxLength:"64" writeOnly:"true" doc:"A passkey confirmation from POST /api/v1/auth/passkeys/confirmation, in place of the password."`
}

// PasskeyConfirmation proves that the account's owner just used one of its passkeys. It
// stands in for the current password once, on the session that made it. One collected from a
// desktop hand-off stands in only for the hand-off's action.
type PasskeyConfirmation struct {
	Confirmation string    `json:"confirmation"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

// Ceremony purposes.
const (
	ceremonySignIn   = "sign-in"
	ceremonyRegister = "register"
	ceremonyConfirm  = "confirm"
)

type ceremony struct {
	purpose, owner, session string
	// handoff is the passkey hand-off an e2ee-handoff ceremony was started for.
	handoff string
	data    webauthn.SessionData
	expires time.Time
}

type confirmation struct {
	owner, session string
	// action is empty for a confirmation made with a passkey on this session. One collected
	// from a desktop hand-off holds the hand-off's action, and works only for it.
	action  string
	expires time.Time
}

func (c ceremony) expiry() time.Time     { return c.expires }
func (c confirmation) expiry() time.Time { return c.expires }

type expiring interface{ expiry() time.Time }

// putPending adds an entry to one of the bounded in-memory maps. Expired entries are
// dropped first; when the map is still full, the entry that expires soonest makes room, so
// a flood of requests can never refuse everyone.
func putPending[T expiring](m map[string]T, key string, v T) {
	now := time.Now()
	for k, x := range m {
		if now.After(x.expiry()) {
			delete(m, k)
		}
	}
	if len(m) >= maxPending {
		oldest, first := "", time.Time{}
		for k, x := range m {
			if oldest == "" || x.expiry().Before(first) {
				oldest, first = k, x.expiry()
			}
		}
		delete(m, oldest)
	}
	m[key] = v
}

// takePending removes an entry and returns it if it hasn't expired. Every entry is used once.
func takePending[T expiring](m map[string]T, key string) (T, bool) {
	v, ok := m[key]
	delete(m, key)
	if !ok || time.Now().After(v.expiry()) {
		var zero T
		return zero, false
	}
	return v, true
}

func newPasskeys(config PasskeyConfig) (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPID:                  config.RPID,
		RPDisplayName:         "IRCord",
		RPOrigins:             config.Origins,
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
	})
}

// passkeyUser is an account as WebAuthn sees it. The user handle is the account ID, a
// random value with no personal data in it.
type passkeyUser struct {
	account     storage.Account
	credentials []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte                         { return []byte(u.account.ID) }
func (u passkeyUser) WebAuthnName() string                       { return u.account.Username }
func (u passkeyUser) WebAuthnDisplayName() string                { return u.account.Username }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

// PasskeysEnabled reports whether this server offers passkeys.
func (s *Service) PasskeysEnabled() bool { return s.webauthn != nil }

// PasskeyRPID returns the relying-party ID passkeys are bound to, or "" while passkeys are off.
func (s *Service) PasskeyRPID() string {
	if s == nil || s.webauthn == nil {
		return ""
	}
	return s.webauthn.Config.RPID
}

// PasskeyNameProblem says what is wrong with a passkey name, or "" when it can be used.
func PasskeyNameProblem(name string) string {
	switch {
	case name == "":
		return "Give the passkey a name."
	case utf8.RuneCountInString(name) > maxPasskeyName:
		return "Passkey names can be at most 64 characters."
	case strings.ContainsAny(name, "\r\n\x00"):
		return "Passkey names must use one line."
	}
	return ""
}

func (s *Service) putCeremony(c ceremony) string {
	id := random(24)
	c.expires = time.Now().Add(ceremonyLifetime)
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if c.purpose == ceremonySignIn {
		putPending(s.signIns, id, c)
	} else {
		putPending(s.ceremonies, id, c)
	}
	return id
}

// allowCeremony counts a signed-in ceremony against the account's budget.
func (s *Service) allowCeremony(owner string) error {
	if !s.allow("ceremony "+owner, ceremoniesPerAccount, time.Minute) {
		slog.Warn("Passkey requests limited", "account", owner)
		return ErrLimited
	}
	return nil
}

// lockedSignInHash checks, with the account's credential lock held, that no password change
// or reset is in progress, and returns the current password hash a new session is tied to.
// Reading it under the lock means a password change that just finished can't make the new
// session fail.
func (s *Service) lockedSignInHash(account storage.Account) (string, error) {
	if op, err := s.loadOperation(account.Username); err != nil {
		return "", ErrUnavailable
	} else if op != nil {
		// Only the new password can finish the operation.
		return "", ErrSignInPaused
	}
	_, hash, err := s.store.AccountByID(account.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return "", ErrSession
	} else if err != nil {
		return "", ErrUnavailable
	}
	return hash, nil
}

// takeCeremony returns a pending ceremony for its purpose, account and session. A ceremony
// is used once, whatever the outcome, so a replayed answer is refused.
func (s *Service) takeCeremony(id, purpose string, p Principal) (ceremony, error) {
	s.pendingMu.Lock()
	c, ok := takePending(s.ceremonies, id)
	s.pendingMu.Unlock()
	if !ok || c.purpose != purpose || c.owner != p.Account.ID || c.session != p.Session.ID {
		return ceremony{}, ErrCeremonyExpired
	}
	return c, nil
}

func options(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, ErrUnavailable
	}
	return raw, nil
}

// passkeyUserFor loads an account's passkeys as WebAuthn credentials.
func (s *Service) passkeyUserFor(account storage.Account) (passkeyUser, []storage.StoredPasskey, error) {
	stored, err := s.store.Passkeys(account.ID)
	if err != nil {
		return passkeyUser{}, nil, ErrUnavailable
	}
	user := passkeyUser{account: account}
	for _, p := range stored {
		var credential webauthn.Credential
		if err := json.Unmarshal(p.Credential, &credential); err != nil {
			return passkeyUser{}, nil, ErrUnavailable
		}
		user.credentials = append(user.credentials, credential)
	}
	return user, stored, nil
}

// PasskeySignInOptions starts a sign-in with a passkey. The options name no account and no
// credential, so they ask for no username and reveal nothing about accounts.
func (s *Service) PasskeySignInOptions(r *http.Request) (PasskeyOptions, error) {
	if s.webauthn == nil {
		return PasskeyOptions{}, ErrPasskeysOff
	}
	if ip := s.clientIP(r); !s.allow("passkey "+limitKey(ip), passkeyOptionRequests, time.Minute) {
		slog.Warn("Passkey sign-in requests limited", "client", s.logClient(ip))
		return PasskeyOptions{}, ErrLimited
	}
	assertion, data, err := s.webauthn.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return PasskeyOptions{}, ErrUnavailable
	}
	raw, err := options(assertion.Response)
	if err != nil {
		return PasskeyOptions{}, err
	}
	return PasskeyOptions{Ceremony: s.putCeremony(ceremony{purpose: ceremonySignIn, data: *data}), Options: raw}, nil
}

// PasskeySignIn finishes a sign-in with a passkey. It starts a session the same way a
// password sign-in does, so the device list, its limit and the sign-in hooks all apply.
func (s *Service) PasskeySignIn(w http.ResponseWriter, r *http.Request, in PasskeyAssertion) (LoginResult, error) {
	if s.webauthn == nil {
		return LoginResult{}, ErrPasskeysOff
	}
	if !s.limit(r) {
		return LoginResult{}, ErrLimited
	}
	s.pendingMu.Lock()
	c, ok := takePending(s.signIns, in.Ceremony)
	s.pendingMu.Unlock()
	// The library also refuses session data that names an account; this keeps the rule here.
	if !ok || c.purpose != ceremonySignIn {
		return LoginResult{}, ErrCeremonyExpired
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil {
		slog.Info("Passkey sign-in failed", "client", s.logClient(s.clientIP(r)), "reason", "unreadable answer")
		return LoginResult{}, ErrPasskeyFailed
	}
	var used storage.StoredPasskey
	var storageErr error
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		p, err := s.store.PasskeyByCredentialID(rawID)
		if err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				storageErr = err
			}
			return nil, err
		}
		// The library also compares the user handle with the account; this keeps the rule here.
		if string(userHandle) != p.Owner {
			return nil, errors.New("the passkey belongs to another account")
		}
		account, _, err := s.store.AccountByID(p.Owner)
		if err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				storageErr = err
			}
			return nil, err
		}
		var credential webauthn.Credential
		if err := json.Unmarshal(p.Credential, &credential); err != nil {
			storageErr = err
			return nil, err
		}
		used = p
		return passkeyUser{account: account, credentials: []webauthn.Credential{credential}}, nil
	}
	user, credential, err := s.webauthn.ValidatePasskeyLogin(handler, c.data, parsed)
	if storageErr != nil {
		return LoginResult{}, ErrUnavailable
	}
	if err != nil {
		slog.Info("Passkey sign-in failed", "client", s.logClient(s.clientIP(r)))
		return LoginResult{}, ErrPasskeyFailed
	}
	account := user.(passkeyUser).account
	lock := s.credentialLock(account.Username)
	lock.Lock()
	defer lock.Unlock()
	// A reset or password change in progress blocks every sign-in until it finishes.
	hash, err := s.lockedSignInHash(account)
	if err != nil {
		return LoginResult{}, err
	}
	if err := s.recordUse(used, credential); err != nil {
		return LoginResult{}, err
	}
	if err = s.store.Touch(account.ID); err != nil {
		return LoginResult{}, ErrUnavailable
	}
	account.LastSeenAt = time.Now().UTC()
	account.ExpiresAt = account.LastSeenAt.Add(storage.AccountRetention)
	result := LoginResult{account}
	return result, s.startSession(w, r, result, hash)
}

// recordUse saves a passkey's last use and its updated signature counter. A counter that
// went backwards is logged, not refused: synced passkeys always report zero, and the
// signature itself has already been checked.
func (s *Service) recordUse(p storage.StoredPasskey, credential *webauthn.Credential) error {
	if credential.Authenticator.CloneWarning {
		slog.Warn("A passkey's signature counter went backwards", "account", p.Owner, "passkey", p.ID)
		credential.Authenticator.CloneWarning = false
	}
	raw, err := json.Marshal(credential)
	if err != nil {
		return ErrUnavailable
	}
	if err := s.store.UsePasskey(p.ID, raw); err != nil {
		return ErrUnavailable
	}
	return nil
}

func passkeyView(p storage.StoredPasskey) Passkey {
	v := Passkey{ID: p.ID, Name: p.Name, CreatedAt: p.CreatedAt, Encryption: p.Wrapped}
	if !p.UsedAt.IsZero() {
		used := p.UsedAt
		v.LastUsedAt = &used
	}
	var credential webauthn.Credential
	if json.Unmarshal(p.Credential, &credential) == nil {
		v.Synced = credential.Flags.BackupEligible
	}
	return v
}

// Passkeys lists the signed-in account's passkeys.
func (s *Service) Passkeys(p Principal) (PasskeyList, error) {
	if !s.SessionActive(p) {
		return PasskeyList{}, ErrSession
	}
	stored, err := s.store.Passkeys(p.Account.ID)
	if err != nil {
		return PasskeyList{}, ErrUnavailable
	}
	out := PasskeyList{Passkeys: []Passkey{}}
	for _, v := range stored {
		out.Passkeys = append(out.Passkeys, passkeyView(v))
	}
	return out, nil
}

// prove checks what a signed-in account offers in place of its current password: a passkey
// confirmation when one is given, otherwise the password itself. action is the desktop
// hand-off action the operation is, or empty for any other operation.
func (s *Service) prove(p Principal, password, confirmation, action string) error {
	if confirmation != "" {
		return s.useConfirmation(p, confirmation, action)
	}
	if password == "" {
		return InvalidError{"Enter your current password, or confirm with a passkey."}
	}
	return s.checkPassword(p.Account.ID, password)
}

// PasskeyRegistrationOptions starts adding a passkey. It needs the current password or a
// passkey confirmation, so a stolen session can't add a lasting way in. Authenticators
// that already hold one of the account's passkeys are excluded.
func (s *Service) PasskeyRegistrationOptions(p Principal, proof PasskeyProof) (PasskeyOptions, error) {
	if s.webauthn == nil {
		return PasskeyOptions{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return PasskeyOptions{}, ErrSession
	}
	if err := s.allowCeremony(p.Account.ID); err != nil {
		return PasskeyOptions{}, err
	}
	// The limit is checked before the proof, so a full account doesn't use up a
	// confirmation or a password check.
	user, _, err := s.passkeyUserFor(p.Account)
	if err != nil {
		return PasskeyOptions{}, err
	}
	if len(user.credentials) >= MaxPasskeys {
		return PasskeyOptions{}, ErrPasskeyLimit
	}
	if err := s.prove(p, proof.Password, proof.Confirmation, ""); err != nil {
		return PasskeyOptions{}, err
	}
	creation, data, err := s.webauthn.BeginRegistration(user,
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithExclusions(webauthn.Credentials(user.credentials).CredentialDescriptors()),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
		webauthn.WithExtensions(webauthn.WithExtensionCredProps()))
	if err != nil {
		return PasskeyOptions{}, ErrUnavailable
	}
	raw, err := options(creation.Response)
	if err != nil {
		return PasskeyOptions{}, err
	}
	return PasskeyOptions{Ceremony: s.putCeremony(ceremony{purpose: ceremonyRegister, owner: p.Account.ID, session: p.Session.ID, data: *data}), Options: raw}, nil
}

// AddPasskey finishes adding a passkey on the session that started it.
func (s *Service) AddPasskey(p Principal, in PasskeyRegistration) (Passkey, error) {
	if s.webauthn == nil {
		return Passkey{}, ErrPasskeysOff
	}
	name := strings.TrimSpace(in.Name)
	if reason := PasskeyNameProblem(name); reason != "" {
		return Passkey{}, InvalidError{reason}
	}
	c, err := s.takeCeremony(in.Ceremony, ceremonyRegister, p)
	if err != nil {
		return Passkey{}, err
	}
	if !s.SessionActive(p) {
		return Passkey{}, ErrSession
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(in.Credential)
	if err != nil {
		return Passkey{}, ErrPasskeyRejected
	}
	user, _, err := s.passkeyUserFor(p.Account)
	if err != nil {
		return Passkey{}, err
	}
	credential, err := s.webauthn.CreateCredential(user, c.data, parsed)
	if err != nil {
		slog.Info("Adding a passkey failed", "account", p.Account.ID, "error", err)
		return Passkey{}, ErrPasskeyRejected
	}
	raw, err := json.Marshal(credential)
	if err != nil {
		return Passkey{}, ErrUnavailable
	}
	stored := storage.StoredPasskey{ID: random(18), Owner: p.Account.ID, Name: name, CredentialID: credential.ID, Credential: raw, CreatedAt: time.Now().UTC()}
	switch err := s.store.AddPasskey(stored, p.Session.ID, MaxPasskeys); {
	case errors.Is(err, storage.ErrPasskeyLimit):
		return Passkey{}, ErrPasskeyLimit
	case errors.Is(err, storage.ErrPasskeyTaken):
		return Passkey{}, ErrPasskeyExists
	case errors.Is(err, storage.ErrNotFound):
		return Passkey{}, ErrSession
	case err != nil:
		return Passkey{}, ErrUnavailable
	}
	slog.Info("Passkey added", "account", p.Account.ID, "passkey", stored.ID)
	return passkeyView(stored), nil
}

// RenamePasskey changes the name of one of the signed-in account's passkeys.
func (s *Service) RenamePasskey(p Principal, id, name string) (Passkey, error) {
	if !s.SessionActive(p) {
		return Passkey{}, ErrSession
	}
	name = strings.TrimSpace(name)
	if reason := PasskeyNameProblem(name); reason != "" {
		return Passkey{}, InvalidError{reason}
	}
	if err := s.store.RenamePasskey(p.Account.ID, id, name); errors.Is(err, storage.ErrNotFound) {
		return Passkey{}, ErrPasskeyGone
	} else if err != nil {
		return Passkey{}, ErrUnavailable
	}
	stored, err := s.store.Passkeys(p.Account.ID)
	if err != nil {
		return Passkey{}, ErrUnavailable
	}
	for _, v := range stored {
		if v.ID == id {
			return passkeyView(v), nil
		}
	}
	return Passkey{}, ErrPasskeyGone
}

// RemovePasskey removes one of the signed-in account's passkeys.
func (s *Service) RemovePasskey(p Principal, id string) error {
	if !s.SessionActive(p) {
		return ErrSession
	}
	if err := s.store.DeletePasskey(p.Account.ID, id); errors.Is(err, storage.ErrNotFound) {
		return ErrPasskeyGone
	} else if err != nil {
		return ErrUnavailable
	}
	slog.Info("Passkey removed", "account", p.Account.ID, "passkey", id)
	return nil
}

// PasskeyConfirmationOptions starts a confirmation with one of the account's passkeys.
func (s *Service) PasskeyConfirmationOptions(p Principal) (PasskeyOptions, error) {
	if s.webauthn == nil {
		return PasskeyOptions{}, ErrPasskeysOff
	}
	if !s.SessionActive(p) {
		return PasskeyOptions{}, ErrSession
	}
	if err := s.allowCeremony(p.Account.ID); err != nil {
		return PasskeyOptions{}, err
	}
	user, _, err := s.passkeyUserFor(p.Account)
	if err != nil {
		return PasskeyOptions{}, err
	}
	if len(user.credentials) == 0 {
		return PasskeyOptions{}, ErrNoPasskeys
	}
	assertion, data, err := s.webauthn.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return PasskeyOptions{}, ErrUnavailable
	}
	raw, err := options(assertion.Response)
	if err != nil {
		return PasskeyOptions{}, err
	}
	return PasskeyOptions{Ceremony: s.putCeremony(ceremony{purpose: ceremonyConfirm, owner: p.Account.ID, session: p.Session.ID, data: *data}), Options: raw}, nil
}

// ConfirmPasskey finishes a confirmation. The result stands in for the current password
// once, within five minutes, on this session.
func (s *Service) ConfirmPasskey(p Principal, in PasskeyAssertion) (PasskeyConfirmation, error) {
	if s.webauthn == nil {
		return PasskeyConfirmation{}, ErrPasskeysOff
	}
	c, err := s.takeCeremony(in.Ceremony, ceremonyConfirm, p)
	if err != nil {
		return PasskeyConfirmation{}, err
	}
	if !s.SessionActive(p) {
		return PasskeyConfirmation{}, ErrSession
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil {
		return PasskeyConfirmation{}, ErrPasskeyRejected
	}
	user, stored, err := s.passkeyUserFor(p.Account)
	if err != nil {
		return PasskeyConfirmation{}, err
	}
	credential, err := s.webauthn.ValidateLogin(user, c.data, parsed)
	if err != nil {
		slog.Info("Passkey confirmation failed", "account", p.Account.ID)
		return PasskeyConfirmation{}, ErrPasskeyRejected
	}
	for _, v := range stored {
		if string(v.CredentialID) == string(credential.ID) {
			if err := s.recordUse(v, credential); err != nil {
				return PasskeyConfirmation{}, err
			}
		}
	}
	token := random(24)
	expires := time.Now().Add(confirmationLifetime)
	s.pendingMu.Lock()
	putPending(s.confirmations, token, confirmation{owner: p.Account.ID, session: p.Session.ID, expires: expires})
	s.pendingMu.Unlock()
	return PasskeyConfirmation{Confirmation: token, ExpiresAt: expires.UTC()}, nil
}

// useConfirmation spends a passkey confirmation made on the same session for action, which is
// empty where no desktop hand-off action applies. A confirmation collected from a hand-off is
// refused, and spent, everywhere but its own action.
func (s *Service) useConfirmation(p Principal, token, action string) error {
	s.pendingMu.Lock()
	c, ok := takePending(s.confirmations, token)
	s.pendingMu.Unlock()
	if !ok || c.owner != p.Account.ID || c.session != p.Session.ID {
		return ErrConfirmation
	}
	if c.action != "" && c.action != action {
		slog.Warn("Passkey confirmation used for another action", "account", p.Account.ID, "action", c.action, "used", action)
		return ErrConfirmationAction
	}
	return nil
}
