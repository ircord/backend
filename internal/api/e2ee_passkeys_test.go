package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ircord/backend/internal/auth"
	"ircord/backend/internal/irc"
)

func TestE2EEPasskeyWrapsAndRecordOverHTTP(t *testing.T) {
	app, server, store, _ := authenticatedApp(t, func(o *irc.Options) { o.E2EE = true })
	service := auth.New(store, auth.Options{Registration: true, Passkeys: &auth.PasskeyConfig{RPID: "localhost", Origins: []string{"http://localhost:3000"}}})
	defer service.Close()
	app.options.Auth = service
	base := server.URL + "/api/v1/e2ee"
	aliceClient, bobClient := cookieClient(), cookieClient()
	alice, bob := register(t, aliceClient, server.URL), register(t, bobClient, server.URL)
	addPasskey := func(owner, id string) {
		t.Helper()
		if _, err := store.DB.Exec("INSERT INTO passkeys(id,owner,credential_id,credential,name,created_ns) VALUES(?,?,?,?,?,?)", id, owner, "cred-"+id, "{}", "Key "+id, time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	addPasskey(alice.Account.ID, "alicekey")
	addPasskey(alice.Account.ID, "aliceother")
	addPasskey(bob.Account.ID, "bobkey")
	wrap := map[string]any{"generation": 1, "wrap": b64("sealed-seed")}

	request(t, cookieClient(), "GET", base+"/passkey-wraps", nil, 401)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", wrap, 409)
	request(t, aliceClient, "PUT", base+"/identity", map[string]any{"identityKey": b64("alice-key")}, 200)
	request(t, bobClient, "PUT", base+"/identity", map[string]any{"identityKey": b64("bob-key")}, 200)

	// Size limits and ownership.
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", map[string]any{"generation": 1, "wrap": ""}, 422)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", map[string]any{"generation": 1, "wrap": b64(strings.Repeat("x", e2eeMaxPasskeyWrap+1))}, 422)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/bobkey", wrap, 404)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", map[string]any{"generation": 2, "wrap": b64("sealed-seed")}, 409)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", wrap, 204)
	request(t, bobClient, "PUT", base+"/passkey-wraps/bobkey", wrap, 204)

	var listed E2EEWrappedPasskeys
	json.Unmarshal(request(t, aliceClient, "GET", base+"/passkey-wraps", nil, 200), &listed)
	if listed.RPID != "localhost" || len(listed.Passkeys) != 1 || listed.Passkeys[0].PasskeyID != "alicekey" || string(listed.Passkeys[0].CredentialID) != "cred-alicekey" || listed.Passkeys[0].Name != "Key alicekey" {
		t.Fatalf("listed %+v", listed)
	}
	var got E2EEPasskeyWrap
	json.Unmarshal(request(t, aliceClient, "GET", base+"/passkey-wraps/alicekey", nil, 200), &got)
	if string(got.Wrap) != "sealed-seed" || got.Generation != 1 {
		t.Fatalf("wrap %+v", got)
	}
	request(t, bobClient, "GET", base+"/passkey-wraps/alicekey", nil, 404)
	request(t, bobClient, "DELETE", base+"/passkey-wraps/alicekey", nil, 404)
	request(t, aliceClient, "GET", base+"/passkey-wraps/aliceother", nil, 404)

	// The passkey list says which passkeys can add devices.
	var passkeys auth.PasskeyList
	json.Unmarshal(request(t, aliceClient, "GET", server.URL+"/api/v1/auth/passkeys", nil, 200), &passkeys)
	if len(passkeys.Passkeys) != 2 || !passkeys.Passkeys[0].Encryption || passkeys.Passkeys[1].Encryption {
		t.Fatalf("passkeys %+v", passkeys)
	}

	// Switching it off keeps the passkey.
	request(t, aliceClient, "DELETE", base+"/passkey-wraps/alicekey", nil, 204)
	request(t, aliceClient, "DELETE", base+"/passkey-wraps/alicekey", nil, 404)
	json.Unmarshal(request(t, aliceClient, "GET", server.URL+"/api/v1/auth/passkeys", nil, 200), &passkeys)
	if len(passkeys.Passkeys) != 2 || passkeys.Passkeys[0].Encryption {
		t.Fatalf("after switching off %+v", passkeys)
	}

	// Removing the passkey removes its wrap.
	request(t, aliceClient, "PUT", base+"/passkey-wraps/alicekey", wrap, 204)
	request(t, aliceClient, "DELETE", server.URL+"/api/v1/auth/passkeys/alicekey", nil, 204)
	request(t, aliceClient, "GET", base+"/passkey-wraps/alicekey", nil, 404)
	json.Unmarshal(request(t, aliceClient, "GET", base+"/passkey-wraps", nil, 200), &listed)
	if len(listed.Passkeys) != 0 {
		t.Fatalf("after removing the passkey %+v", listed)
	}

	// The record: opaque, bounded, and replaced only by a higher counter.
	request(t, aliceClient, "GET", base+"/record", nil, 404)
	record := func(counter int64, body string) map[string]any {
		return map[string]any{"generation": 1, "counter": counter, "record": b64(body)}
	}
	request(t, aliceClient, "PUT", base+"/record", map[string]any{"generation": 1, "counter": 1, "record": b64(strings.Repeat("x", e2eeMaxRecord+1))}, 422)
	request(t, aliceClient, "PUT", base+"/record", record(0, "r"), 422)
	request(t, aliceClient, "PUT", base+"/record", record(1<<53, "r"), 422)
	var stored E2EERecord
	json.Unmarshal(request(t, aliceClient, "PUT", base+"/record", record(3, "r3"), 200), &stored)
	if stored.Counter != 3 || string(stored.Record) != "r3" {
		t.Fatalf("stored %+v", stored)
	}
	request(t, aliceClient, "PUT", base+"/record", record(3, "r3"), 200)
	request(t, aliceClient, "PUT", base+"/record", record(3, "other"), 409)
	request(t, aliceClient, "PUT", base+"/record", record(2, "r2"), 409)
	request(t, aliceClient, "PUT", base+"/record", map[string]any{"generation": 2, "counter": 4, "record": b64("r4")}, 409)
	request(t, aliceClient, "PUT", base+"/record", record(4, "r4"), 200)
	request(t, bobClient, "GET", base+"/record", nil, 404)
	json.Unmarshal(request(t, aliceClient, "GET", base+"/record", nil, 200), &stored)
	if stored.Counter != 4 || string(stored.Record) != "r4" || stored.Generation != 1 {
		t.Fatalf("read %+v", stored)
	}

	// Starting fresh removes the wraps and the record of the old identity.
	request(t, aliceClient, "PUT", base+"/passkey-wraps/aliceother", wrap, 204)
	request(t, aliceClient, "PUT", base+"/identity", map[string]any{"identityKey": b64("alice-new"), "reset": true}, 200)
	request(t, aliceClient, "GET", base+"/passkey-wraps/aliceother", nil, 404)
	request(t, aliceClient, "GET", base+"/record", nil, 404)
	request(t, aliceClient, "PUT", base+"/passkey-wraps/aliceother", wrap, 409)
	request(t, bobClient, "GET", base+"/passkey-wraps/bobkey", nil, 200)
}

func TestE2EEPasskeyRoutesOffWithEncryption(t *testing.T) {
	_, server, _, _ := authenticatedApp(t)
	alice := cookieClient()
	register(t, alice, server.URL)
	for _, r := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/v1/e2ee/passkey-wraps", nil},
		{"GET", "/api/v1/e2ee/passkey-wraps/key", nil},
		{"PUT", "/api/v1/e2ee/passkey-wraps/key", map[string]any{"generation": 1, "wrap": b64("w")}},
		{"DELETE", "/api/v1/e2ee/passkey-wraps/key", nil},
		{"GET", "/api/v1/e2ee/record", nil},
		{"PUT", "/api/v1/e2ee/record", map[string]any{"generation": 1, "counter": 1, "record": b64("r")}},
	} {
		if !strings.Contains(string(request(t, alice, r.method, server.URL+r.path, r.body, 404)), "not turned on") {
			t.Fatalf("%s %s did not explain that encryption is off", r.method, r.path)
		}
	}
}
