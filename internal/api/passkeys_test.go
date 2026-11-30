package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/descope/virtualwebauthn"
	"ircord/backend/internal/auth"
)

var testPasskeyRP = virtualwebauthn.RelyingParty{ID: "localhost", Name: "IRCord", Origin: "http://localhost:3000"}

func TestPasskeysOverHTTP(t *testing.T) {
	app, server, store, _ := authenticatedApp(t)
	service := auth.New(store, auth.Options{Registration: true, Passkeys: &auth.PasskeyConfig{RPID: "localhost", Origins: []string{"http://localhost:3000"}}})
	defer service.Close()
	app.options.Auth = service
	if !strings.Contains(string(request(t, cookieClient(), "GET", server.URL+"/api/v1/auth/registration", nil, 200)), `"passkeys":true`) {
		t.Fatal("the registration policy doesn't offer passkeys")
	}
	laptop := cookieClient()
	account := register(t, laptop, server.URL)
	request(t, cookieClient(), "GET", server.URL+"/api/v1/auth/passkeys", nil, 401)
	request(t, laptop, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": "wrong-password"}, 403)

	device := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(account.Account.ID)})
	credential := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	device.AddCredential(credential)
	var options auth.PasskeyOptions
	json.Unmarshal(request(t, laptop, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": account.Password}, 200), &options)
	creation, err := virtualwebauthn.ParseAttestationOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	var added auth.Passkey
	json.Unmarshal(request(t, laptop, "POST", server.URL+"/api/v1/auth/passkeys", map[string]any{"ceremony": options.Ceremony, "name": "Laptop", "credential": json.RawMessage(virtualwebauthn.CreateAttestationResponse(testPasskeyRP, device, credential, *creation))}, 201), &added)
	if added.ID == "" || added.Name != "Laptop" {
		t.Fatalf("unexpected passkey %+v", added)
	}

	// A new browser signs in with the passkey alone.
	phone := cookieClient()
	json.Unmarshal(request(t, phone, "POST", server.URL+"/api/v1/auth/passkeys/sign-in/options", nil, 200), &options)
	assertion, err := virtualwebauthn.ParseAssertionOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	credential.Counter++
	answer := json.RawMessage(virtualwebauthn.CreateAssertionResponse(testPasskeyRP, device, credential, *assertion))
	var signedIn auth.LoginResult
	json.Unmarshal(request(t, phone, "POST", server.URL+"/api/v1/auth/passkeys/sign-in", map[string]any{"ceremony": options.Ceremony, "credential": answer}, 200), &signedIn)
	if signedIn.Account.ID != account.Account.ID {
		t.Fatal("signed in to the wrong account")
	}
	request(t, phone, "POST", server.URL+"/api/v1/auth/passkeys/sign-in", map[string]any{"ceremony": options.Ceremony, "credential": answer}, 409)
	var list auth.PasskeyList
	json.Unmarshal(request(t, phone, "GET", server.URL+"/api/v1/auth/passkeys", nil, 200), &list)
	if len(list.Passkeys) != 1 || list.Passkeys[0].LastUsedAt == nil {
		t.Fatalf("unexpected passkeys %+v", list)
	}
	request(t, phone, "PATCH", server.URL+"/api/v1/auth/passkeys/"+added.ID, map[string]string{"name": "Work laptop"}, 200)

	// The desktop app signs in through the phone's browser.
	verifier := strings.Repeat("s", 64)
	sum := sha256.Sum256([]byte(verifier))
	var code auth.HandoffCode
	json.Unmarshal(request(t, phone, "POST", server.URL+"/api/v1/auth/handoff", map[string]string{"challenge": base64.RawURLEncoding.EncodeToString(sum[:])}, 200), &code)
	request(t, cookieClient(), "POST", server.URL+"/api/v1/auth/handoff", map[string]string{"challenge": base64.RawURLEncoding.EncodeToString(sum[:])}, 401)
	desktop := cookieClient()
	request(t, desktop, "POST", server.URL+"/api/v1/auth/handoff/exchange", map[string]string{"code": code.Code, "verifier": verifier}, 200)
	request(t, desktop, "GET", server.URL+"/api/v1/bootstrap", nil, 200)
	request(t, cookieClient(), "POST", server.URL+"/api/v1/auth/handoff/exchange", map[string]string{"code": code.Code, "verifier": verifier}, 401)

	// A passkey confirmation stands in for the password when deleting the account.
	json.Unmarshal(request(t, phone, "POST", server.URL+"/api/v1/auth/passkeys/confirmation/options", nil, 200), &options)
	if assertion, err = virtualwebauthn.ParseAssertionOptions(string(options.Options)); err != nil {
		t.Fatal(err)
	}
	credential.Counter++
	var confirmed auth.PasskeyConfirmation
	json.Unmarshal(request(t, phone, "POST", server.URL+"/api/v1/auth/passkeys/confirmation", map[string]any{"ceremony": options.Ceremony, "credential": json.RawMessage(virtualwebauthn.CreateAssertionResponse(testPasskeyRP, device, credential, *assertion))}, 200), &confirmed)
	request(t, phone, "DELETE", server.URL+"/api/v1/auth/passkeys/"+added.ID, nil, 204)
	request(t, phone, "DELETE", server.URL+"/api/v1/auth/passkeys/"+added.ID, nil, 404)
	request(t, phone, "DELETE", server.URL+"/api/v1/auth/account", map[string]string{"confirmation": confirmed.Confirmation}, 204)
	request(t, laptop, "GET", server.URL+"/api/v1/bootstrap", nil, 401)
}

func TestPasskeyRoutesWhenOff(t *testing.T) {
	_, server, _, _ := authenticatedApp(t)
	client := cookieClient()
	if !strings.Contains(string(request(t, client, "GET", server.URL+"/api/v1/auth/registration", nil, 200)), `"passkeys":false`) {
		t.Fatal("the registration policy offers passkeys that are off")
	}
	request(t, client, "POST", server.URL+"/api/v1/auth/passkeys/sign-in/options", nil, 404)
	register(t, client, server.URL)
	request(t, client, "GET", server.URL+"/api/v1/auth/passkeys", nil, 200)
	request(t, client, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": "correct-horse-battery"}, 404)
}

// A desktop app changes the password and deletes the account with a passkey confirmation it
// collected from a browser signed in to the same account.
func TestPasskeyConfirmationHandoffOverHTTP(t *testing.T) {
	app, server, store, _ := authenticatedApp(t)
	service := auth.New(store, auth.Options{Registration: true, Passkeys: &auth.PasskeyConfig{RPID: "localhost", Origins: []string{"http://localhost:3000"}}})
	defer service.Close()
	app.options.Auth = service
	desktop := cookieClient()
	account := register(t, desktop, server.URL)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "password"}, 409)

	device := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(account.Account.ID)})
	credential := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	device.AddCredential(credential)
	var options auth.PasskeyOptions
	json.Unmarshal(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": account.Password}, 200), &options)
	creation, err := virtualwebauthn.ParseAttestationOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys", map[string]any{"ceremony": options.Ceremony, "name": "Laptop", "credential": json.RawMessage(virtualwebauthn.CreateAttestationResponse(testPasskeyRP, device, credential, *creation))}, 201)

	browser := cookieClient()
	request(t, browser, "POST", server.URL+"/api/v1/auth/login", account.credentials(), 200)
	confirm := func() string {
		t.Helper()
		json.Unmarshal(request(t, browser, "POST", server.URL+"/api/v1/auth/passkeys/confirmation/options", nil, 200), &options)
		assertion, err := virtualwebauthn.ParseAssertionOptions(string(options.Options))
		if err != nil {
			t.Fatal(err)
		}
		credential.Counter++
		var confirmed auth.PasskeyConfirmation
		json.Unmarshal(request(t, browser, "POST", server.URL+"/api/v1/auth/passkeys/confirmation", map[string]any{"ceremony": options.Ceremony, "credential": json.RawMessage(virtualwebauthn.CreateAssertionResponse(testPasskeyRP, device, credential, *assertion))}, 200), &confirmed)
		return confirmed.Confirmation
	}
	handoff := func(action string) string {
		t.Helper()
		var h auth.ConfirmHandoff
		json.Unmarshal(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": action}, 201), &h)
		request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/collect", nil, 409)
		var view auth.ConfirmHandoffView
		json.Unmarshal(request(t, browser, "GET", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID, nil, 200), &view)
		if view.Action != action {
			t.Fatalf("reading returned action %q, want %q", view.Action, action)
		}
		var done auth.ConfirmHandoffCompleted
		json.Unmarshal(request(t, browser, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/complete", map[string]string{"confirmation": confirm()}, 200), &done)
		if done.Action != action {
			t.Fatalf("completing returned action %q, want %q", done.Action, action)
		}
		request(t, browser, "GET", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID, nil, 404)
		request(t, browser, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/collect", nil, 404)
		var c auth.PasskeyConfirmation
		json.Unmarshal(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/collect", nil, 200), &c)
		request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/collect", nil, 404)
		return c.Confirmation
	}

	// Signed out, nothing works; another account's browser can't complete the hand-off.
	request(t, cookieClient(), "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "password"}, 401)
	var h auth.ConfirmHandoff
	json.Unmarshal(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "password"}, 201), &h)
	stranger := cookieClient()
	register(t, stranger, server.URL)
	// The browser page reads the stored action before the passkey prompt; others can't.
	var view auth.ConfirmHandoffView
	json.Unmarshal(request(t, browser, "GET", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID, nil, 200), &view)
	if view.Action != "password" || !view.ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatalf("read %+v for hand-off %+v", view, h)
	}
	request(t, stranger, "GET", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID, nil, 404)
	request(t, cookieClient(), "GET", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID, nil, 401)
	request(t, stranger, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/complete", map[string]string{"confirmation": "made-up"}, 404)
	request(t, browser, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs/"+h.ID+"/complete", map[string]string{"confirmation": "made-up"}, 403)

	// The action is required and must be one the server knows.
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", nil, 422)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "add-passkey"}, 422)

	// A confirmation collected for one action is refused by every other route, and spent.
	wrong := handoff("password")
	if !strings.Contains(string(request(t, desktop, "DELETE", server.URL+"/api/v1/auth/account", map[string]string{"confirmation": wrong}, 403)), "made for something else") {
		t.Fatal("deleting the account with a password confirmation wasn't refused for its action")
	}
	request(t, desktop, "POST", server.URL+"/api/v1/auth/password", map[string]string{"confirmation": wrong, "password": "battery-staple-horse"}, 403)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/password", map[string]string{"confirmation": handoff("delete-account"), "password": "battery-staple-horse"}, 403)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"confirmation": handoff("password")}, 403)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/handoff", map[string]string{"challenge": "47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU", "confirmation": handoff("delete-account")}, 403)

	// The collected confirmation changes the password from the app, once.
	confirmed := handoff("password")
	request(t, desktop, "POST", server.URL+"/api/v1/auth/password", map[string]string{"confirmation": confirmed, "password": "battery-staple-horse"}, 204)
	request(t, desktop, "POST", server.URL+"/api/v1/auth/password", map[string]string{"confirmation": confirmed, "password": "another-staple-horse"}, 403)

	// The password change signed the browser out; sign it in again with the new password.
	request(t, browser, "POST", server.URL+"/api/v1/auth/login", map[string]string{"username": account.Username, "password": "battery-staple-horse"}, 200)
	request(t, desktop, "DELETE", server.URL+"/api/v1/auth/account", map[string]string{"confirmation": handoff("delete-account")}, 204)
	request(t, browser, "GET", server.URL+"/api/v1/bootstrap", nil, 401)
}

// An account can have 8 confirmation hand-offs waiting; the ninth is refused until they expire.
func TestPasskeyConfirmationHandoffLimitOverHTTP(t *testing.T) {
	app, server, store, _ := authenticatedApp(t)
	service := auth.New(store, auth.Options{Registration: true, Passkeys: &auth.PasskeyConfig{RPID: "localhost", Origins: []string{"http://localhost:3000"}}})
	defer service.Close()
	app.options.Auth = service
	desktop := cookieClient()
	account := register(t, desktop, server.URL)
	device := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(account.Account.ID)})
	credential := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	device.AddCredential(credential)
	var options auth.PasskeyOptions
	json.Unmarshal(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": account.Password}, 200), &options)
	creation, err := virtualwebauthn.ParseAttestationOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys", map[string]any{"ceremony": options.Ceremony, "name": "Laptop", "credential": json.RawMessage(virtualwebauthn.CreateAttestationResponse(testPasskeyRP, device, credential, *creation))}, 201)

	for i := 0; i < 8; i++ {
		request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "password"}, 201)
	}
	if !strings.Contains(string(request(t, desktop, "POST", server.URL+"/api/v1/auth/passkeys/confirmation-handoffs", map[string]string{"action": "password"}, 409)), "Too many passkey confirmations") {
		t.Fatal("the ninth hand-off wasn't refused for the limit")
	}
}
