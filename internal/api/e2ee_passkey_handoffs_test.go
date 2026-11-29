package api

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ircord/backend/internal/irc"
	"ircord/backend/internal/storage"
)

func TestE2EEPasskeyHandoffsOverHTTP(t *testing.T) {
	_, server, store, _ := authenticatedApp(t, func(o *irc.Options) { o.E2EE = true })
	base := server.URL + "/api/v1/e2ee/passkey-handoffs"
	app, bobClient := cookieClient(), cookieClient()
	alice := register(t, app, server.URL)
	register(t, bobClient, server.URL)
	browser := cookieClient()
	request(t, browser, "POST", server.URL+"/api/v1/auth/login", alice.credentials(), 200)

	request(t, cookieClient(), "POST", base, nil, 401)
	create := func() E2EEPasskeyHandoff {
		t.Helper()
		var h E2EEPasskeyHandoff
		if err := json.Unmarshal(request(t, app, "POST", base, nil, 200), &h); err != nil {
			t.Fatal(err)
		}
		if len(h.ID) != 22 || len(h.Secret) != storage.E2EEPasskeyHandoffSecretSize || time.Until(h.ExpiresAt) > storage.E2EEPasskeyHandoffLifetime || time.Until(h.ExpiresAt) < storage.E2EEPasskeyHandoffLifetime-time.Minute {
			t.Fatalf("hand-off %+v", h)
		}
		return h
	}
	h := create()
	if other := create(); other.ID == h.ID || bytes.Equal(other.Secret, h.Secret) {
		t.Fatal("hand-offs share an ID or secret")
	}

	// Another account's browser can't read it, and doesn't use it up.
	request(t, bobClient, "POST", base+"/"+h.ID+"/take", nil, 404)
	request(t, cookieClient(), "POST", base+"/"+h.ID+"/take", nil, 401)
	request(t, browser, "POST", base+"/short/take", nil, 422)

	// Another session of the same account reads it once.
	var got E2EEPasskeyHandoffSecret
	json.Unmarshal(request(t, browser, "POST", base+"/"+h.ID+"/take", nil, 200), &got)
	if !bytes.Equal(got.Secret, h.Secret) {
		t.Fatalf("secret %x, want %x", got.Secret, h.Secret)
	}
	request(t, browser, "POST", base+"/"+h.ID+"/take", nil, 404)
	request(t, app, "POST", base+"/"+h.ID+"/take", nil, 404)

	// An expired hand-off can't be read.
	expired := create()
	if _, err := store.DB.Exec("UPDATE e2ee_passkey_handoffs SET created_ns=? WHERE id=?", time.Now().Add(-storage.E2EEPasskeyHandoffLifetime-time.Second).UnixNano(), expired.ID); err != nil {
		t.Fatal(err)
	}
	request(t, browser, "POST", base+"/"+expired.ID+"/take", nil, 404)

	// Unexpired hand-offs are bounded per account.
	for i := 1; i < storage.E2EEMaxPasskeyHandoffs; i++ {
		create()
	}
	request(t, app, "POST", base, nil, 409)
	request(t, bobClient, "POST", base, nil, 200)
}

func TestE2EEPasskeyHandoffsOffWithEncryption(t *testing.T) {
	_, server, _, _ := authenticatedApp(t)
	alice := cookieClient()
	register(t, alice, server.URL)
	for _, r := range []struct{ method, path string }{
		{"POST", "/api/v1/e2ee/passkey-handoffs"},
		{"POST", "/api/v1/e2ee/passkey-handoffs/AAAAAAAAAAAAAAAAAAAAAA/take"},
	} {
		if !strings.Contains(string(request(t, alice, r.method, server.URL+r.path, nil, 404)), "not turned on") {
			t.Fatalf("%s %s did not explain that encryption is off", r.method, r.path)
		}
	}
}
