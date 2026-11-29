package api

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/storage"
)

// Adding a device to encrypted chats with a passkey (ircord/issues#236). A
// device that holds the identity key stores a wrap per enabled passkey and an
// account record; a new device reads them and opens them itself. Both are
// opaque: the server checks whose they are and how large, never what they hold.

// Size bounds after base64 decoding. A wrap is at most 1,406 bytes: a version,
// an account name of up to 255 bytes, the identity key, a credential ID of up
// to 1,023 bytes, salt, nonce and the sealed seed. A record seals at most
// 65,536 bytes of JSON plus its header and tag.
const (
	e2eeMaxPasskeyWrap = 2048
	e2eeMaxRecord      = 66 << 10
)

type E2EEPasskeyPath struct {
	PasskeyID string `path:"passkeyId" minLength:"1" maxLength:"64" pattern:"^[A-Za-z0-9_-]+$" doc:"The passkey's ID, as the passkey list gives it."`
}

type E2EEWrappedPasskey struct {
	PasskeyID    string    `json:"passkeyId"`
	Name         string    `json:"name"`
	CredentialID []byte    `json:"credentialId" doc:"The passkey's WebAuthn credential ID, for allowCredentials when asking this passkey for its secret."`
	CreatedAt    time.Time `json:"createdAt" doc:"When the wrap was stored."`
}

type E2EEWrappedPasskeys struct {
	RPID     string               `json:"rpId,omitempty" doc:"The relying-party ID the passkeys belong to. Absent while passkeys are turned off on this server; the wraps can't be used then."`
	Passkeys []E2EEWrappedPasskey `json:"passkeys" nullable:"false" doc:"Your passkeys that can add a device, oldest first."`
}

type E2EEPasskeyWrap struct {
	PasskeyID  string    `json:"passkeyId"`
	Generation int64     `json:"generation" doc:"The identity generation the wrap was made under."`
	Wrap       []byte    `json:"wrap" doc:"The identity key's seed, sealed under the passkey's secret. Clients check it; the server does not."`
	CreatedAt  time.Time `json:"createdAt"`
}

type E2EEPasskeyWrapInput struct {
	E2EEPasskeyPath
	Body struct {
		Generation int64  `json:"generation" minimum:"1" doc:"The identity generation the wrap was made under. A wrap made under any generation other than the current one is refused."`
		Wrap       []byte `json:"wrap" doc:"The sealed wrap, 1 to 2,048 bytes."`
	}
}

type E2EERecord struct {
	Generation int64     `json:"generation" doc:"The identity generation the record was made under."`
	Counter    int64     `json:"counter" doc:"Goes up with every new record."`
	Record     []byte    `json:"record" doc:"The sealed account record. Clients check it; the server does not."`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type E2EERecordInput struct {
	Body struct {
		Generation int64 `json:"generation" minimum:"1" doc:"The identity generation the record was made under. A record made under any generation other than the current one is refused."`
		// The maximum, 2^53 - 1, is the largest counter every client holds exactly.
		Counter int64  `json:"counter" minimum:"1" maximum:"9007199254740991" doc:"Must be above the stored record's counter, and at most 2^53 - 1."`
		Record  []byte `json:"record" doc:"The sealed record, 1 to 67,584 bytes."`
	}
}

type E2EEPasskeyHandoffPath struct {
	ID string `path:"handoffId" minLength:"22" maxLength:"22" pattern:"^[A-Za-z0-9_-]+$" doc:"The hand-off's ID, as creating it gave it."`
}

type E2EEPasskeyHandoffInput struct {
	Body struct {
		PasskeyID string `json:"passkeyId" minLength:"1" maxLength:"64" pattern:"^[A-Za-z0-9_-]+$" doc:"The passkey to turn on, as the passkey list gives it. Only an assertion of this passkey releases the secret."`
	}
}

type E2EEPasskeyHandoff struct {
	ID           string    `json:"id" doc:"Give this to the browser page; it is not secret."`
	PasskeyID    string    `json:"passkeyId" doc:"The passkey the hand-off is for."`
	CredentialID string    `json:"credentialId" doc:"The passkey's WebAuthn credential ID, base64url without padding, as allowCredentials lists it. Open the sealed result with it."`
	Secret       []byte    `json:"secret" doc:"32 random bytes. Keep them in the app: the page takes them from the server with an assertion of the passkey and seals them into its result, which shows the app that page made it."`
	ExpiresAt    time.Time `json:"expiresAt" doc:"After this the page can no longer take the secret."`
}

type E2EEPasskeyHandoffTakeInput struct {
	// The ID is declared inline: huma doesn't read path parameters from an
	// embedded struct next to a body.
	ID   string `path:"handoffId" minLength:"22" maxLength:"22" pattern:"^[A-Za-z0-9_-]+$" doc:"The hand-off's ID, as creating it gave it."`
	Body auth.PasskeyAssertion
}

type E2EEPasskeyHandoffSecret struct {
	Secret []byte `json:"secret" doc:"The 32 bytes the app received when it created the hand-off."`
}

// passkeyAuth returns the sign-in service that checks passkey assertions, or
// answers that passkeys are off.
func (s *Server) passkeyAuth() (*auth.Service, error) {
	if s.options.Auth == nil || !s.options.Auth.PasskeysEnabled() {
		return nil, authError(auth.ErrPasskeysOff)
	}
	return s.options.Auth, nil
}

// e2eeStaleGeneration answers a write made under an identity that is no longer current.
func e2eeStaleGeneration(err error) error {
	if errors.Is(err, storage.ErrE2EEConflict) {
		return problem(409, "Your encryption identity changed, or this account has none yet. Read your directory, then try again.", problemResourceConflict)
	}
	return e2eeFailure(err)
}

func (s *Server) registerE2EEPasskeys() {
	const tag = "End-to-end encryption"
	op := func(id, method, path, summary, description string) huma.Operation {
		return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Description: description + " Experimental; answers 404 while the server operator has not turned encryption on.", Tags: []string{tag}}
	}
	noContent := func(o huma.Operation) huma.Operation { o.DefaultStatus = 204; return o }
	passkeyBody := func(o huma.Operation) huma.Operation { o.MaxBodyBytes = passkeyBodyBytes; return o }

	huma.Register(s.API, op("list-e2ee-passkey-wraps", "GET", "/api/v1/e2ee/passkey-wraps", "List the passkeys that can add a device",
		"Your passkeys that have a wrap of your identity key, with the relying-party ID they belong to. A new device asks one of them for its secret, then reads that passkey's wrap. Removing a passkey, an operator's password reset and starting fresh remove wraps."),
		func(ctx context.Context, _ *struct{}) (*Output[E2EEWrappedPasskeys], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			wraps, err := store.E2EEPasskeyWraps(owner(ctx))
			if err != nil {
				return nil, e2eeFailure(err)
			}
			out := E2EEWrappedPasskeys{RPID: s.options.Auth.PasskeyRPID(), Passkeys: []E2EEWrappedPasskey{}}
			for _, w := range wraps {
				out.Passkeys = append(out.Passkeys, E2EEWrappedPasskey{PasskeyID: w.Passkey, Name: w.Name, CredentialID: w.CredentialID, CreatedAt: w.CreatedAt})
			}
			return &Output[E2EEWrappedPasskeys]{Body: out}, nil
		})

	huma.Register(s.API, op("get-e2ee-passkey-wrap", "GET", "/api/v1/e2ee/passkey-wraps/{passkeyId}", "Read a passkey's wrap",
		"The wrap of your identity key stored for one of your passkeys. Only that passkey's secret opens it. 404 means the passkey has no wrap."),
		func(ctx context.Context, in *E2EEPasskeyPath) (*Output[E2EEPasskeyWrap], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			w, err := store.E2EEPasskeyWrap(owner(ctx), in.PasskeyID)
			if err != nil {
				return nil, e2eeFailure(err)
			}
			return &Output[E2EEPasskeyWrap]{Body: E2EEPasskeyWrap{PasskeyID: w.Passkey, Generation: w.Generation, Wrap: w.Wrap, CreatedAt: w.CreatedAt}}, nil
		})

	huma.Register(s.API, noContent(op("put-e2ee-passkey-wrap", "PUT", "/api/v1/e2ee/passkey-wraps/{passkeyId}", "Let a passkey add devices",
		"Stores a wrap of your identity key for one of your passkeys, in place of any earlier one, so the passkey can add a device to your encrypted chats. Only a device that holds the identity key can make one. 404 means the passkey isn't yours or was removed; 409 means your identity changed since the wrap was made, or this account has no identity yet.")),
		func(ctx context.Context, in *E2EEPasskeyWrapInput) (*struct{}, error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			if !blobOK(in.Body.Wrap, e2eeMaxPasskeyWrap) {
				return nil, tooLarge("wrap", e2eeMaxPasskeyWrap)
			}
			return nil, e2eeStaleGeneration(store.PutE2EEPasskeyWrap(owner(ctx), in.PasskeyID, in.Body.Generation, in.Body.Wrap))
		})

	huma.Register(s.API, noContent(op("delete-e2ee-passkey-wrap", "DELETE", "/api/v1/e2ee/passkey-wraps/{passkeyId}", "Stop a passkey adding devices",
		"Removes the wrap stored for one of your passkeys. The passkey still signs you in. Devices already added with it keep their keys. 404 means the passkey had no wrap.")),
		func(ctx context.Context, in *E2EEPasskeyPath) (*struct{}, error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			return nil, e2eeFailure(store.DeleteE2EEPasskeyWrap(owner(ctx), in.PasskeyID))
		})

	huma.Register(s.API, op("create-e2ee-passkey-handoff", "POST", "/api/v1/e2ee/passkey-handoffs", "Start a passkey hand-off",
		"Makes a single-use hand-off for one of your passkeys, with a random secret that can be taken for 5 minutes. A desktop app makes one before it opens a browser page to turn that passkey on: the page, signed in to the same account, takes the secret with an assertion of the passkey and seals it into its result, so the app knows that page made it. 404 means the passkey isn't yours or was removed, or passkeys are turned off; 409 means this account has 8 unexpired hand-offs; wait for them to expire."),
		func(ctx context.Context, in *E2EEPasskeyHandoffInput) (*Output[E2EEPasskeyHandoff], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			if _, err = s.passkeyAuth(); err != nil {
				return nil, err
			}
			h, err := store.CreateE2EEPasskeyHandoff(owner(ctx), in.Body.PasskeyID)
			if err != nil {
				return nil, e2eeFailure(err)
			}
			return &Output[E2EEPasskeyHandoff]{Body: E2EEPasskeyHandoff{ID: h.ID, PasskeyID: h.Passkey, CredentialID: base64.RawURLEncoding.EncodeToString(h.CredentialID), Secret: h.Secret, ExpiresAt: h.ExpiresAt}}, nil
		})

	huma.Register(s.API, op("e2ee-passkey-handoff-challenge", "POST", "/api/v1/e2ee/passkey-handoffs/{handoffId}/challenge", "Start taking a passkey hand-off's secret",
		"Returns WebAuthn request options that allow only the hand-off's passkey. Pass them to navigator.credentials.get, with the PRF extension, and send the answer to take the secret. The challenge is valid once, for five minutes, on this session and for this hand-off. 404 means the hand-off doesn't exist, expired, was taken, belongs to another account, or passkeys are turned off."),
		func(ctx context.Context, in *E2EEPasskeyHandoffPath) (*Output[auth.PasskeyOptions], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			service, err := s.passkeyAuth()
			if err != nil {
				return nil, err
			}
			passkey, err := store.E2EEPasskeyHandoffPasskey(owner(ctx), in.ID)
			if err != nil {
				return nil, e2eeFailure(err)
			}
			return authResult(service.PasskeyHandoffOptions(principal(ctx), in.ID, passkey))
		})

	huma.Register(s.API, passkeyBody(op("take-e2ee-passkey-handoff", "POST", "/api/v1/e2ee/passkey-handoffs/{handoffId}/take", "Take a passkey hand-off's secret",
		"Checks an assertion of the hand-off's passkey for a challenge from this hand-off's challenge route on this session, then returns the secret and removes the hand-off, so the secret is released only once. 404 means the hand-off doesn't exist, expired, was already taken, or belongs to another account, or passkeys are turned off; 409 means the challenge expired or was already used; 422 means the assertion isn't one of the hand-off's passkey or couldn't be checked. A refused assertion leaves the hand-off; ask for a new challenge.")),
		func(ctx context.Context, in *E2EEPasskeyHandoffTakeInput) (*Output[E2EEPasskeyHandoffSecret], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			service, err := s.passkeyAuth()
			if err != nil {
				return nil, err
			}
			passkey, err := store.E2EEPasskeyHandoffPasskey(owner(ctx), in.ID)
			if err != nil {
				return nil, e2eeFailure(err)
			}
			if err = service.VerifyPasskeyHandoff(principal(ctx), in.ID, passkey, in.Body); err != nil {
				return nil, authError(err)
			}
			secret, err := store.TakeE2EEPasskeyHandoff(owner(ctx), in.ID, passkey)
			if err != nil {
				return nil, e2eeFailure(err)
			}
			return &Output[E2EEPasskeyHandoffSecret]{Body: E2EEPasskeyHandoffSecret{Secret: secret}}, nil
		})

	huma.Register(s.API, op("get-e2ee-record", "GET", "/api/v1/e2ee/record", "Read your account record",
		"The account record your devices sealed under your identity key: verification marks, encrypted conversations and how each device was added. A device added with a passkey reads it, as a device approved with a code receives the same from its approver. 404 means no device stored one under the current identity."),
		func(ctx context.Context, _ *struct{}) (*Output[E2EERecord], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			r, err := store.E2EERecord(owner(ctx))
			if err != nil {
				return nil, e2eeFailure(err)
			}
			return &Output[E2EERecord]{Body: E2EERecord{Generation: r.Generation, Counter: r.Counter, Record: r.Record, UpdatedAt: r.UpdatedAt}}, nil
		})

	huma.Register(s.API, op("put-e2ee-record", "PUT", "/api/v1/e2ee/record", "Store your account record",
		"Replaces the stored account record with one of a higher counter. Storing the same record again changes nothing. The answer is the record now stored. 409 means a record with this counter or a higher one is stored, your identity changed, or this account has no identity yet: read the record, merge, and write it with a counter above the stored one."),
		func(ctx context.Context, in *E2EERecordInput) (*Output[E2EERecord], error) {
			store, err := s.e2eeStore()
			if err != nil {
				return nil, err
			}
			if !blobOK(in.Body.Record, e2eeMaxRecord) {
				return nil, tooLarge("record", e2eeMaxRecord)
			}
			r, _, err := store.PutE2EERecord(owner(ctx), in.Body.Generation, in.Body.Counter, in.Body.Record)
			if errors.Is(err, storage.ErrE2EEConflict) {
				return nil, problem(409, "A record with this counter or a higher one is stored, your encryption identity changed, or this account has no identity yet. Read the record and your directory, then try again.", problemResourceConflict)
			} else if err != nil {
				return nil, e2eeFailure(err)
			}
			return &Output[E2EERecord]{Body: E2EERecord{Generation: r.Generation, Counter: r.Counter, Record: r.Record, UpdatedAt: r.UpdatedAt}}, nil
		})
}
