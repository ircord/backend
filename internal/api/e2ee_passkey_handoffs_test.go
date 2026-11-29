package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/irc"
	"ircord/backend/internal/storage"
)

// testPasskey is a passkey added over HTTP, with the authenticator that holds it.
type testPasskey struct {
	id         string
	device     virtualwebauthn.Authenticator
	credential *virtualwebauthn.Credential
}

func addTestPasskeyOverHTTP(t *testing.T, client *http.Client, base string, account testAccount, name string) testPasskey {
	t.Helper()
	device := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(account.Account.ID)})
	credential := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	device.AddCredential(credential)
	var options auth.PasskeyOptions
	json.Unmarshal(request(t, client, "POST", base+"/api/v1/auth/passkeys/registration/options", map[string]string{"password": account.Password}, 200), &options)
	creation, err := virtualwebauthn.ParseAttestationOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	var added auth.Passkey
	json.Unmarshal(request(t, client, "POST", base+"/api/v1/auth/passkeys", map[string]any{"ceremony": options.Ceremony, "name": name, "credential": json.RawMessage(virtualwebauthn.CreateAttestationResponse(testPasskeyRP, device, credential, *creation))}, 201), &added)
	return testPasskey{id: added.ID, device: device, credential: &credential}
}

// answer makes the passkey's assertion for the options.
func (p testPasskey) answer(t *testing.T, options auth.PasskeyOptions) json.RawMessage {
	t.Helper()
	assertion, err := virtualwebauthn.ParseAssertionOptions(string(options.Options))
	if err != nil {
		t.Fatal(err)
	}
	p.credential.Counter++
	return json.RawMessage(virtualwebauthn.CreateAssertionResponse(testPasskeyRP, p.device, *p.credential, *assertion))
}

func TestE2EEPasskeyHandoffsOverHTTP(t *testing.T) {
	app, server, store, _ := authenticatedApp(t, func(o *irc.Options) { o.E2EE = true })
	service := auth.New(store, auth.Options{Registration: true, Passkeys: &auth.PasskeyConfig{RPID: "localhost", Origins: []string{"http://localhost:3000"}}})
	defer service.Close()
	app.options.Auth = service
	base := server.URL + "/api/v1/e2ee/passkey-handoffs"
	desktop, bobClient := cookieClient(), cookieClient()
	alice, bob := register(t, desktop, server.URL), register(t, bobClient, server.URL)
	browser := cookieClient()
	request(t, browser, "POST", server.URL+"/api/v1/auth/login", alice.credentials(), 200)
	key := addTestPasskeyOverHTTP(t, browser, server.URL, alice, "Laptop")
	other := addTestPasskeyOverHTTP(t, browser, server.URL, alice, "Phone")
	bobKey := addTestPasskeyOverHTTP(t, bobClient, server.URL, bob, "Bob's")

	request(t, cookieClient(), "POST", base, map[string]string{"passkeyId": key.id}, 401)
	request(t, desktop, "POST", base, map[string]string{"passkeyId": bobKey.id}, 404)
	request(t, desktop, "POST", base, map[string]string{}, 422)
	create := func(passkey string) E2EEPasskeyHandoff {
		t.Helper()
		var h E2EEPasskeyHandoff
		if err := json.Unmarshal(request(t, desktop, "POST", base, map[string]string{"passkeyId": passkey}, 200), &h); err != nil {
			t.Fatal(err)
		}
		if len(h.ID) != 22 || h.PasskeyID != passkey || len(h.Secret) != storage.E2EEPasskeyHandoffSecretSize || time.Until(h.ExpiresAt) > storage.E2EEPasskeyHandoffLifetime || time.Until(h.ExpiresAt) < storage.E2EEPasskeyHandoffLifetime-time.Minute {
			t.Fatalf("hand-off %+v", h)
		}
		return h
	}
	challenge := func(client *http.Client, id string) auth.PasskeyOptions {
		t.Helper()
		var options auth.PasskeyOptions
		json.Unmarshal(request(t, client, "POST", base+"/"+id+"/challenge", nil, 200), &options)
		return options
	}
	take := func(client *http.Client, id string, options auth.PasskeyOptions, credential json.RawMessage, status int) []byte {
		t.Helper()
		return request(t, client, "POST", base+"/"+id+"/take", map[string]any{"ceremony": options.Ceremony, "credential": credential}, status)
	}
	h := create(key.id)
	if second := create(key.id); second.ID == h.ID || bytes.Equal(second.Secret, h.Secret) {
		t.Fatal("hand-offs share an ID or secret")
	}
	// The app learns the credential ID before it opens the sealed result.
	if want := base64.RawURLEncoding.EncodeToString(key.credential.ID); h.CredentialID != want {
		t.Fatalf("credential ID %q, want %q", h.CredentialID, want)
	}
	if got := create(other.id).CredentialID; got != base64.RawURLEncoding.EncodeToString(other.credential.ID) {
		t.Fatalf("second passkey's credential ID %q", got)
	}

	// The challenge allows only the hand-off's passkey.
	options := challenge(browser, h.ID)
	var allowed struct {
		AllowCredentials []struct {
			ID string `json:"id"`
		} `json:"allowCredentials"`
		UserVerification string `json:"userVerification"`
	}
	json.Unmarshal(options.Options, &allowed)
	if len(allowed.AllowCredentials) != 1 || allowed.AllowCredentials[0].ID != base64.RawURLEncoding.EncodeToString(key.credential.ID) || allowed.UserVerification != "required" {
		t.Fatalf("options allow more than the hand-off's passkey: %s", options.Options)
	}

	// Another account's browser gets neither a challenge nor the secret.
	request(t, bobClient, "POST", base+"/"+h.ID+"/challenge", nil, 404)
	take(bobClient, h.ID, options, bobKey.answer(t, options), 404)
	request(t, cookieClient(), "POST", base+"/"+h.ID+"/challenge", nil, 401)
	request(t, browser, "POST", base+"/short/challenge", nil, 422)

	// No assertion, or one that can't be read, is refused.
	request(t, browser, "POST", base+"/"+h.ID+"/take", map[string]any{}, 422)
	take(browser, h.ID, challenge(browser, h.ID), json.RawMessage(`{}`), 422)

	// Another of the account's passkeys is refused, and that challenge is used up.
	options = challenge(browser, h.ID)
	take(browser, h.ID, options, other.answer(t, options), 422)
	take(browser, h.ID, options, key.answer(t, options), 409)

	// A challenge works only on the session and for the hand-off it was made for.
	options = challenge(browser, h.ID)
	take(desktop, h.ID, options, key.answer(t, options), 409)
	options = challenge(browser, create(key.id).ID)
	take(browser, h.ID, options, key.answer(t, options), 409)

	// The hand-off's passkey releases the secret once, to another session of the account.
	options = challenge(browser, h.ID)
	answer := key.answer(t, options)
	var got E2EEPasskeyHandoffSecret
	json.Unmarshal(take(browser, h.ID, options, answer, 200), &got)
	if !bytes.Equal(got.Secret, h.Secret) {
		t.Fatalf("secret %x, want %x", got.Secret, h.Secret)
	}
	take(browser, h.ID, options, answer, 404)
	request(t, browser, "POST", base+"/"+h.ID+"/challenge", nil, 404)

	// A replayed challenge is refused for another hand-off too.
	next := create(key.id)
	take(browser, next.ID, options, answer, 409)

	// An expired hand-off offers no challenge and no secret.
	options = challenge(browser, next.ID)
	if _, err := store.DB.Exec("UPDATE e2ee_passkey_handoffs SET created_ns=? WHERE id=?", time.Now().Add(-storage.E2EEPasskeyHandoffLifetime-time.Second).UnixNano(), next.ID); err != nil {
		t.Fatal(err)
	}
	take(browser, next.ID, options, key.answer(t, options), 404)
	request(t, browser, "POST", base+"/"+next.ID+"/challenge", nil, 404)

	// A hand-off for the second passkey allows only that passkey, and it releases the secret.
	second := create(other.id)
	options = challenge(browser, second.ID)
	json.Unmarshal(options.Options, &allowed)
	if len(allowed.AllowCredentials) != 1 || allowed.AllowCredentials[0].ID != base64.RawURLEncoding.EncodeToString(other.credential.ID) {
		t.Fatalf("options for the second passkey: %s", options.Options)
	}
	take(browser, second.ID, options, key.answer(t, options), 422)
	options = challenge(browser, second.ID)
	json.Unmarshal(take(browser, second.ID, options, other.answer(t, options), 200), &got)
	if !bytes.Equal(got.Secret, second.Secret) {
		t.Fatalf("secret %x, want %x", got.Secret, second.Secret)
	}

	// Removing the passkey removes its hand-offs.
	gone := create(other.id)
	request(t, browser, "DELETE", server.URL+"/api/v1/auth/passkeys/"+other.id, nil, 204)
	request(t, browser, "POST", base+"/"+gone.ID+"/challenge", nil, 404)

	// Unexpired hand-offs are bounded per account. Alice has 2 now.
	for i := 2; i < storage.E2EEMaxPasskeyHandoffs; i++ {
		create(key.id)
	}
	request(t, desktop, "POST", base, map[string]string{"passkeyId": key.id}, 409)
	request(t, bobClient, "POST", base, map[string]string{"passkeyId": bobKey.id}, 200)
}

func TestE2EEPasskeyHandoffsNeedPasskeys(t *testing.T) {
	_, server, _, _ := authenticatedApp(t, func(o *irc.Options) { o.E2EE = true })
	alice := cookieClient()
	register(t, alice, server.URL)
	request(t, alice, "POST", server.URL+"/api/v1/e2ee/passkey-handoffs", map[string]string{"passkeyId": "key"}, 404)
	request(t, alice, "POST", server.URL+"/api/v1/e2ee/passkey-handoffs/AAAAAAAAAAAAAAAAAAAAAA/challenge", nil, 404)
}

func TestE2EEPasskeyHandoffsOffWithEncryption(t *testing.T) {
	_, server, _, _ := authenticatedApp(t)
	alice := cookieClient()
	register(t, alice, server.URL)
	for _, r := range []struct {
		path string
		body any
	}{
		{"/api/v1/e2ee/passkey-handoffs", map[string]string{"passkeyId": "key"}},
		{"/api/v1/e2ee/passkey-handoffs/AAAAAAAAAAAAAAAAAAAAAA/challenge", nil},
		{"/api/v1/e2ee/passkey-handoffs/AAAAAAAAAAAAAAAAAAAAAA/take", map[string]any{"ceremony": "c", "credential": map[string]any{}}},
	} {
		if !strings.Contains(string(request(t, alice, "POST", server.URL+r.path, r.body, 404)), "not turned on") {
			t.Fatalf("POST %s did not explain that encryption is off", r.path)
		}
	}
}
