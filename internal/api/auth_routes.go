package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/storage"
)

// devicesUpdatedEvent tells an account's connections that its signed-in devices changed;
// clients showing the list read it again. It carries no device data.
type devicesUpdatedEvent struct {
	V    int    `json:"v" enum:"1"`
	Type string `json:"type" enum:"devices.updated"`
}
type requestKey struct{}
type principalKey struct{}
type httpState struct {
	Writer  http.ResponseWriter
	Request *http.Request
}

func principal(ctx context.Context) auth.Principal {
	p, _ := ctx.Value(principalKey{}).(auth.Principal)
	return p
}
func httpRequest(ctx context.Context) httpState {
	v, _ := ctx.Value(requestKey{}).(httpState)
	return v
}
func authError(err error) error {
	var invalid auth.InvalidError
	switch {
	case errors.Is(err, auth.ErrUnauthorized), errors.Is(err, auth.ErrSession), errors.Is(err, auth.ErrPasskeyFailed), errors.Is(err, auth.ErrHandoffFailed):
		return huma.Error401Unauthorized(capitalize(err.Error()))
	case errors.Is(err, auth.ErrLimited):
		return huma.Error429TooManyRequests(capitalize(err.Error()))
	case errors.Is(err, auth.ErrRegistration), errors.Is(err, auth.ErrRegistrationKey), errors.Is(err, auth.ErrWrongPassword), errors.Is(err, auth.ErrConfirmation), errors.Is(err, auth.ErrConfirmationAction):
		return huma.Error403Forbidden(capitalize(err.Error()))
	case errors.Is(err, auth.ErrDeviceGone), errors.Is(err, auth.ErrPasskeyGone), errors.Is(err, auth.ErrPasskeysOff), errors.Is(err, auth.ErrConfirmHandoffGone):
		return huma.Error404NotFound(capitalize(err.Error()))
	case errors.Is(err, auth.ErrUsernameTaken), errors.Is(err, auth.ErrNoUpstreamAccount), errors.Is(err, auth.ErrUpstreamRefused),
		errors.Is(err, auth.ErrCeremonyExpired), errors.Is(err, auth.ErrPasskeyLimit), errors.Is(err, auth.ErrPasskeyExists), errors.Is(err, auth.ErrNoPasskeys), errors.Is(err, auth.ErrSignInPaused),
		errors.Is(err, auth.ErrConfirmHandoffPending), errors.Is(err, auth.ErrConfirmHandoffLimit):
		return huma.Error409Conflict(capitalize(err.Error()))
	case errors.Is(err, auth.ErrPasskeyRejected):
		return huma.Error422UnprocessableEntity(capitalize(err.Error()))
	case errors.As(err, &invalid):
		return huma.Error422UnprocessableEntity(invalid.Reason)
	case errors.Is(err, auth.ErrNetworkUnavailable):
		return huma.Error503ServiceUnavailable(capitalize(err.Error()))
	}
	return huma.Error503ServiceUnavailable("Account operation could not be completed.")
}

// capitalize turns an error's text into a sentence for the user.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}
func (s *Server) registerAuth() {
	if s.options.Auth == nil {
		return
	}
	huma.Get(s.API, "/api/v1/auth/registration", func(ctx context.Context, _ *struct{}) (*Output[auth.RegistrationPolicy], error) {
		return &Output[auth.RegistrationPolicy]{Body: s.options.Auth.RegistrationPolicy()}, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "signup", Method: "POST", Path: "/api/v1/auth/signup", DefaultStatus: 201, MaxBodyBytes: 4096}, func(ctx context.Context, in *struct{ Body auth.SignupCredentials }) (*Output[auth.LoginResult], error) {
		r := httpRequest(ctx)
		v, err := s.options.Auth.Signup(r.Writer, r.Request, in.Body)
		if err != nil {
			return nil, authError(err)
		}
		return &Output[auth.LoginResult]{Body: v}, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "login", Method: "POST", Path: "/api/v1/auth/login", MaxBodyBytes: 4096}, func(ctx context.Context, in *struct{ Body auth.Credentials }) (*Output[auth.LoginResult], error) {
		r := httpRequest(ctx)
		v, err := s.options.Auth.Login(r.Writer, r.Request, in.Body)
		if err != nil {
			return nil, authError(err)
		}
		return &Output[auth.LoginResult]{Body: v}, nil
	})
	huma.Get(s.API, "/api/v1/auth/username", func(ctx context.Context, in *struct {
		Name            string `query:"name" maxLength:"64"`
		RegistrationKey string `header:"X-Registration-Key" maxLength:"256" doc:"The sign-up key, when the server requires one. Without it, such a server answers 403."`
	}) (*Output[auth.UsernameCheck], error) {
		v, err := s.options.Auth.CheckUsername(httpRequest(ctx).Request, in.Name, in.RegistrationKey)
		if err != nil {
			return nil, authError(err)
		}
		return &Output[auth.UsernameCheck]{Body: v}, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "change-password", Method: "POST", Path: "/api/v1/auth/password", DefaultStatus: 204, MaxBodyBytes: 4096, Summary: "Change your password", Description: "Requires the account's current password, or a passkey confirmation in its place. Signs out the account's other sessions. 403 means the password is wrong, or the confirmation expired or was collected from a browser for another action; 422 means the new password isn't accepted or no proof was given."}, func(ctx context.Context, in *struct{ Body auth.PasswordChange }) (*struct{}, error) {
		if err := s.options.Auth.ChangePassword(ctx, principal(ctx), in.Body); err != nil {
			return nil, authError(err)
		}
		return nil, nil
	})
	huma.Get(s.API, "/api/v1/auth/session", func(ctx context.Context, _ *struct{}) (*Output[AccountSession], error) {
		return &Output[AccountSession]{Body: AccountSession{func() *storage.Account {
			p := principal(ctx)
			if p.Account.ID == "" {
				return nil
			}
			return &p.Account
		}()}}, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "complete-onboarding", Method: "POST", Path: "/api/v1/auth/onboarding/complete", DefaultStatus: 204, Summary: "Complete or skip profile setup"}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := s.options.Auth.CompleteOnboarding(principal(ctx)); err != nil {
			return nil, authError(err)
		}
		return nil, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "logout", Method: "POST", Path: "/api/v1/auth/logout", DefaultStatus: 204}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := s.options.Auth.Logout(httpRequest(ctx).Writer, principal(ctx)); err != nil {
			return nil, authError(err)
		}
		return nil, nil
	})
	huma.Get(s.API, "/api/v1/auth/devices", func(ctx context.Context, _ *struct{}) (*Output[auth.DeviceList], error) {
		v, err := s.options.Auth.Devices(principal(ctx))
		if err != nil {
			return nil, authError(err)
		}
		if s.options.Activity != nil {
			for i := range v.Devices {
				v.Devices[i].Focal, v.Devices[i].Active = s.options.Activity.DeviceState(owner(ctx), v.Devices[i].ID)
			}
		}
		return &Output[auth.DeviceList]{Body: v}, nil
	})
	huma.Put(s.API, "/api/v1/auth/devices/{id}/notifications", func(ctx context.Context, in *struct {
		ID   string `path:"id" maxLength:"64"`
		Body storage.DevicePreferences
	}) (*Output[auth.Device], error) {
		in.Body.Name = strings.TrimSpace(in.Body.Name)
		if strings.ContainsAny(in.Body.Name, "\r\n\x00") {
			return nil, huma.Error422UnprocessableEntity("Device names must use one line.")
		}
		d, err := s.options.Auth.UpdateDevicePreferences(principal(ctx), in.ID, in.Body)
		if errors.Is(err, storage.ErrDevicePreferenceConflict) {
			return nil, huma.Error409Conflict("Device settings changed. Refresh and try again.")
		}
		if err != nil {
			return nil, authError(err)
		}
		if s.options.Activity != nil {
			s.options.Activity.Changed(owner(ctx))
			d.Focal, d.Active = s.options.Activity.DeviceState(owner(ctx), d.ID)
		}
		return &Output[auth.Device]{Body: d}, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "sign-out-device", Method: "DELETE", Path: "/api/v1/auth/devices/{id}", DefaultStatus: 204, Summary: "Sign out one of your devices", Description: "Revokes the device's session: its event connections close, its push subscriptions are removed, and its next request is rejected. 404 means it is already signed out. Signing out the requesting device also clears its cookie."}, func(ctx context.Context, in *struct {
		ID string `path:"id" maxLength:"64"`
	}) (*struct{}, error) {
		current, err := s.options.Auth.RevokeDevice(principal(ctx), in.ID)
		if err != nil {
			return nil, authError(err)
		}
		if current {
			s.options.Auth.ClearSessionCookie(httpRequest(ctx).Writer)
		}
		return nil, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "delete-account", Method: "DELETE", Path: "/api/v1/auth/account", DefaultStatus: 204, MaxBodyBytes: 4096, Summary: "Delete your account", Description: "Requires the account's current password, or a passkey confirmation in its place. 403 means the password is wrong, or the confirmation expired or was collected from a browser for another action."}, func(ctx context.Context, in *struct{ Body AccountDeletion }) (*struct{}, error) {
		if err := s.options.Auth.DeleteOwn(principal(ctx), in.Body.Password, in.Body.Confirmation); err != nil {
			return nil, authError(err)
		}
		s.options.Auth.ClearSessionCookie(httpRequest(ctx).Writer)
		return nil, nil
	})
	s.registerPasskeys()
}
