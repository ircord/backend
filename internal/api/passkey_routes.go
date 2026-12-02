package api

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/auth"
)

// passkeyBodyBytes bounds a WebAuthn answer: an attestation with its client data and
// extension outputs stays well below this.
const passkeyBodyBytes = 64 << 10

// publicAuthPath reports whether an authentication route works without a session.
func publicAuthPath(method, path string) bool {
	switch path {
	case "/api/v1/auth/signup", "/api/v1/auth/login",
		"/api/v1/auth/passkeys/sign-in/options", "/api/v1/auth/passkeys/sign-in", "/api/v1/auth/handoff/exchange":
		return true
	case "/api/v1/auth/registration", "/api/v1/auth/username":
		return method == "GET" || method == "HEAD"
	}
	return false
}

type passkeyIDInput struct {
	ID string `path:"id" maxLength:"64"`
}

func (s *Server) registerPasskeys() {
	huma.Register(s.API, huma.Operation{OperationID: "passkey-sign-in-options", Method: "POST", Path: "/api/v1/auth/passkeys/sign-in/options", Summary: "Start signing in with a passkey",
		Description: "Returns WebAuthn request options that name no account, so any of the person's passkeys for this server can answer. Pass them to navigator.credentials.get, with conditional mediation for autofill. 404 means passkeys are turned off."},
		func(ctx context.Context, _ *struct{}) (*Output[auth.PasskeyOptions], error) {
			return authResult(s.options.Auth.PasskeySignInOptions(httpRequest(ctx).Request))
		})
	huma.Register(s.API, huma.Operation{OperationID: "passkey-sign-in", Method: "POST", Path: "/api/v1/auth/passkeys/sign-in", MaxBodyBytes: passkeyBodyBytes, Summary: "Sign in with a passkey",
		Description: "Finishes a passkey sign-in and sets the session cookie, like password sign-in. 401 means the passkey isn't registered here or couldn't be checked; 409 means the request expired or sign-in is paused while the account's password changes."},
		func(ctx context.Context, in *struct{ Body auth.PasskeyAssertion }) (*Output[auth.LoginResult], error) {
			r := httpRequest(ctx)
			return authResult(s.options.Auth.PasskeySignIn(r.Writer, r.Request, in.Body))
		})
	huma.Get(s.API, "/api/v1/auth/passkeys", func(ctx context.Context, _ *struct{}) (*Output[auth.PasskeyList], error) {
		return authResult(s.options.Auth.Passkeys(principal(ctx)))
	}, func(o *huma.Operation) { o.OperationID, o.Summary = "list-passkeys", "List your passkeys" })
	huma.Register(s.API, huma.Operation{OperationID: "passkey-registration-options", Method: "POST", Path: "/api/v1/auth/passkeys/registration/options", MaxBodyBytes: 4096, Summary: "Start adding a passkey",
		Description: "Needs the current password or a passkey confirmation. Returns WebAuthn creation options for navigator.credentials.create; authenticators that already hold one of the account's passkeys are excluded. 403 means the password is wrong, or the confirmation expired or was collected from a browser by a desktop app."},
		func(ctx context.Context, in *struct{ Body auth.PasskeyProof }) (*Output[auth.PasskeyOptions], error) {
			return authResult(s.options.Auth.PasskeyRegistrationOptions(principal(ctx), in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "add-passkey", Method: "POST", Path: "/api/v1/auth/passkeys", DefaultStatus: 201, MaxBodyBytes: passkeyBodyBytes, Summary: "Add a passkey",
		Description: "Finishes adding a passkey on the session that started it. 409 means the request expired, the passkey is already added, or the account has 20 passkeys."},
		func(ctx context.Context, in *struct{ Body auth.PasskeyRegistration }) (*Output[auth.Passkey], error) {
			return authResult(s.options.Auth.AddPasskey(principal(ctx), in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "rename-passkey", Method: "PATCH", Path: "/api/v1/auth/passkeys/{id}", MaxBodyBytes: 4096, Summary: "Rename a passkey",
		Description: "404 means the passkey was removed; 422 means the name is empty, longer than 64 characters or more than one line."},
		// The ID is declared inline: huma doesn't read path parameters from an embedded
		// struct next to a body.
		func(ctx context.Context, in *struct {
			ID   string `path:"id" maxLength:"64"`
			Body auth.PasskeyRename
		}) (*Output[auth.Passkey], error) {
			return authResult(s.options.Auth.RenamePasskey(principal(ctx), in.ID, in.Body.Name))
		})
	huma.Register(s.API, huma.Operation{OperationID: "remove-passkey", Method: "DELETE", Path: "/api/v1/auth/passkeys/{id}", DefaultStatus: 204, Summary: "Remove a passkey",
		Description: "The passkey can no longer sign in. The password still can. 404 means it was already removed."},
		func(ctx context.Context, in *passkeyIDInput) (*struct{}, error) {
			if err := s.options.Auth.RemovePasskey(principal(ctx), in.ID); err != nil {
				return nil, authError(err)
			}
			return nil, nil
		})
	huma.Register(s.API, huma.Operation{OperationID: "passkey-confirmation-options", Method: "POST", Path: "/api/v1/auth/passkeys/confirmation/options", Summary: "Start confirming with a passkey",
		Description: "Returns WebAuthn request options for one of the signed-in account's passkeys. 409 means the account has no passkeys."},
		func(ctx context.Context, _ *struct{}) (*Output[auth.PasskeyOptions], error) {
			return authResult(s.options.Auth.PasskeyConfirmationOptions(principal(ctx)))
		})
	huma.Register(s.API, huma.Operation{OperationID: "confirm-passkey", Method: "POST", Path: "/api/v1/auth/passkeys/confirmation", MaxBodyBytes: passkeyBodyBytes, Summary: "Confirm with a passkey",
		Description: "Returns a confirmation that stands in for the current password once, within five minutes, on this session, on every route that takes a confirmation in place of the password: adding a passkey, signing a desktop app in, completing a desktop app's confirmation hand-off, changing the password and deleting the account."},
		func(ctx context.Context, in *struct{ Body auth.PasskeyAssertion }) (*Output[auth.PasskeyConfirmation], error) {
			return authResult(s.options.Auth.ConfirmPasskey(principal(ctx), in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "start-passkey-confirmation-handoff", Method: "POST", Path: "/api/v1/auth/passkeys/confirmation-handoffs", DefaultStatus: 201, MaxBodyBytes: 4096, Summary: "Ask a browser to confirm with a passkey",
		Description: "For a desktop app that can't use passkeys itself. Starts a hand-off for one action on this session, valid for five minutes. Open a browser page with its ID: the page, signed in to the same account, reads the action, confirms with a passkey and completes the hand-off. This session then collects a confirmation of its own that works only for that action. 404 means passkeys are turned off; 409 means the account has no passkeys or 8 hand-offs are waiting; 422 means the action is missing or unknown; 429 means too many passkey requests."},
		func(ctx context.Context, in *struct{ Body auth.ConfirmHandoffStart }) (*Output[auth.ConfirmHandoff], error) {
			return authResult(s.options.Auth.StartConfirmHandoff(principal(ctx), in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "get-passkey-confirmation-handoff", Method: "GET", Path: "/api/v1/auth/passkeys/confirmation-handoffs/{id}", Summary: "Read a desktop app's passkey confirmation request",
		Description: "For the browser page, on any session of the same account: returns the action the app named when it started the hand-off, so the page shows it before the passkey prompt and refuses a link that names another. 404 means the hand-off expired, was already completed or collected, belongs to another account, or passkeys are turned off."},
		func(ctx context.Context, in *passkeyIDInput) (*Output[auth.ConfirmHandoffView], error) {
			return authResult(s.options.Auth.ReadConfirmHandoff(principal(ctx), in.ID))
		})
	huma.Register(s.API, huma.Operation{OperationID: "complete-passkey-confirmation-handoff", Method: "POST", Path: "/api/v1/auth/passkeys/confirmation-handoffs/{id}/complete", MaxBodyBytes: 4096, Summary: "Confirm with a passkey for a desktop app",
		Description: "Spends a passkey confirmation made on this session to complete a desktop app's hand-off for the same account, and returns the action the app named. A hand-off is completed once. 403 means the confirmation expired, belongs to another session or was collected from a hand-off, and the hand-off stays; 404 means the hand-off expired, was already completed, belongs to another account or was started on this session, or passkeys are turned off."},
		// The ID is declared inline: huma doesn't read path parameters from an embedded
		// struct next to a body.
		func(ctx context.Context, in *struct {
			ID   string `path:"id" maxLength:"64"`
			Body auth.ConfirmHandoffCompletion
		}) (*Output[auth.ConfirmHandoffCompleted], error) {
			return authResult(s.options.Auth.CompleteConfirmHandoff(principal(ctx), in.ID, in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "collect-passkey-confirmation-handoff", Method: "POST", Path: "/api/v1/auth/passkeys/confirmation-handoffs/{id}/collect", Summary: "Collect a passkey confirmation from the browser",
		Description: "On the session that started the hand-off, once the browser completed it, returns a confirmation that stands in for the current password once, within five minutes, on this session, only for the hand-off's action: POST /api/v1/auth/password for password, DELETE /api/v1/auth/account for delete-account, POST /api/v1/bots/{botId}/password for bot-password, POST /api/v1/bots/{botId}/handover for bot-handover, DELETE /api/v1/bots/{botId} for bot-delete. The hand-off is removed. 409 means the browser hasn't completed it yet; ask again. 404 means the hand-off expired, was already collected, belongs to another session, or passkeys are turned off."},
		func(ctx context.Context, in *passkeyIDInput) (*Output[auth.PasskeyConfirmation], error) {
			return authResult(s.options.Auth.CollectConfirmHandoff(principal(ctx), in.ID))
		})
	huma.Register(s.API, huma.Operation{OperationID: "start-desktop-handoff", Method: "POST", Path: "/api/v1/auth/handoff", MaxBodyBytes: 4096, Summary: "Sign a desktop app in from this browser",
		Description: "Issues a one-time code for the desktop app that opened this page. Needs the current password or a passkey confirmation, unless this browser signed in within the last five minutes. The code is tied to the app's challenge, is valid for one minute, and works only while this session stays signed in. 403 means the password is wrong, or the confirmation expired or was collected from a browser by a desktop app; 422 means no proof was given."},
		func(ctx context.Context, in *struct{ Body auth.HandoffStart }) (*Output[auth.HandoffCode], error) {
			return authResult(s.options.Auth.StartHandoff(principal(ctx), in.Body))
		})
	huma.Register(s.API, huma.Operation{OperationID: "exchange-desktop-handoff", Method: "POST", Path: "/api/v1/auth/handoff/exchange", MaxBodyBytes: 4096, Summary: "Finish a desktop app sign-in",
		Description: "Trades the code from the browser and the app's secret for a session of the app's own, set as the session cookie. 401 means the code expired, was already used, or doesn't match the secret."},
		func(ctx context.Context, in *struct{ Body auth.HandoffExchange }) (*Output[auth.LoginResult], error) {
			r := httpRequest(ctx)
			return authResult(s.options.Auth.ExchangeHandoff(r.Writer, r.Request, in.Body))
		})
}

func authResult[T any](v T, err error) (*Output[T], error) {
	if err != nil {
		return nil, authError(err)
	}
	return &Output[T]{Body: v}, nil
}
