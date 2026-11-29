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
