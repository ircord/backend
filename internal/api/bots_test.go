package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ircord/backend/internal/admin"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/irc"
	"ircord/backend/internal/model"
	"ircord/backend/internal/storage"
)

// botApp is an app whose home network is a name that never resolves, so every account's
// connection to it stays offline.
func botApp(t *testing.T) (*Server, *httptest.Server, *storage.Store, *auth.Service) {
	t.Helper()
	return authenticatedApp(t, func(o *irc.Options) {
		o.Home = irc.NetworkConfig{ID: "home", Name: "Home", Host: "home.invalid", Port: 6697, TLS: true, Nick: "home"}
	})
}

// botHome gives an account its connection to the home network, before anything reads it.
func botHome(t *testing.T, store *storage.Store, account string) {
	t.Helper()
	cfg := irc.NetworkConfig{ID: "home", Name: "Home", Host: "home.invalid", Port: 6697, TLS: true, Nick: "bot" + account[:6]}
	if err := store.SaveNetwork(account, cfg, false); err != nil {
		t.Fatal(err)
	}
}

type botPerson struct {
	client *http.Client
	testAccount
}

func newPerson(t *testing.T, server *httptest.Server, store *storage.Store, home bool) botPerson {
	t.Helper()
	client := cookieClient()
	account := register(t, client, server.URL)
	if home {
		botHome(t, store, account.Account.ID)
	}
	return botPerson{client, account}
}

func (p botPerson) link(t *testing.T, base string, bot botPerson, status int) []byte {
	t.Helper()
	return request(t, p.client, "POST", base+"/api/v1/bots", map[string]string{"username": bot.Username, "password": bot.Password}, status)
}

func ownerRows(t *testing.T, store *storage.Store) []string {
	t.Helper()
	events, err := store.OwnerEvents(t.Context(), 200)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s", e.Actor, e.Action, e.Target, e.Reason, e.Outcome))
	}
	return out
}

func hasRow(rows []string, want string) bool {
	for _, row := range rows {
		if row == want {
			return true
		}
	}
	return false
}

func TestBotOwnerManagesTheBot(t *testing.T) {
	_, server, store, _ := botApp(t)
	base := server.URL
	alice := newPerson(t, server, store, false)
	carol := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)

	// Adding a bot proves its password, and adding it again changes nothing.
	account := decode[BotAccount](t, alice.link(t, base, robo, 200))
	if account.ID != robo.Account.ID || account.Owner.ID != alice.Account.ID || account.Owner.Username != alice.Username || account.Owner.Source != storage.BotOwnerFromPassword || account.NetworkID != "home" {
		t.Fatalf("unexpected bot %+v", account)
	}
	alice.link(t, base, robo, 200)
	list := decode[Items[BotAccount]](t, request(t, alice.client, "GET", base+"/api/v1/bots", nil, 200))
	if len(list.Items) != 1 || list.Items[0].ID != robo.Account.ID {
		t.Fatal("the list is wrong", list)
	}
	botPath := base + "/api/v1/bots/" + robo.Account.ID

	// Only an account that can manage bots is told so.
	var bootstrap struct {
		Capabilities struct {
			Bots *model.BotCapability `json:"bots"`
		} `json:"capabilities"`
	}
	json.Unmarshal(request(t, alice.client, "GET", base+"/api/v1/bootstrap", nil, 200), &bootstrap)
	if bootstrap.Capabilities.Bots == nil || bootstrap.Capabilities.Bots.MaxBots != storage.MaxBotsPerOwner || !bootstrap.Capabilities.Bots.CanCreate {
		t.Fatal("a normal account isn't offered bots", bootstrap.Capabilities.Bots)
	}
	bootstrap.Capabilities.Bots = nil
	json.Unmarshal(request(t, robo.client, "GET", base+"/api/v1/bootstrap", nil, 200), &bootstrap)
	if bootstrap.Capabilities.Bots != nil {
		t.Fatal("a managed bot is offered bots")
	}

	// The owner edits the bot's profile from their own login.
	saved := decode[model.Member](t, request(t, alice.client, "PATCH", botPath+"/profile", map[string]any{"displayName": "Robo"}, 200))
	if saved.ID != robo.Account.ID || saved.DisplayName != "Robo" {
		t.Fatal("the profile wasn't saved", saved)
	}
	if read := decode[model.Member](t, request(t, alice.client, "GET", botPath+"/profile", nil, 200)); read.DisplayName != "Robo" {
		t.Fatal("the profile wasn't read back", read)
	}
	if own := decode[model.Member](t, request(t, robo.client, "GET", base+"/api/v1/networks/home/profile", nil, 200)); own.DisplayName != "Robo" {
		t.Fatal("the bot's own view didn't change", own)
	}
	request(t, alice.client, "GET", base+"/api/v1/networks/home/profile", nil, 404)

	// A new password needs the owner's own password.
	request(t, alice.client, "POST", botPath+"/password", map[string]string{"current": "not-my-password", "password": "bots-new-password"}, 403)
	result := decode[auth.PasswordResetResult](t, request(t, alice.client, "POST", botPath+"/password", map[string]string{"current": alice.Password, "password": "bots-new-password"}, 200))
	if result.Status != auth.ResetCompleted || result.Username != robo.Username || result.SessionsRevoked != 1 {
		t.Fatalf("result = %+v", result)
	}
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 401)
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": "bots-new-password"}, 200)
	request(t, robo.client, "GET", base+"/api/v1/bootstrap", nil, 401)
	request(t, alice.client, "GET", base+"/api/v1/bootstrap", nil, 200)

	// Every change is recorded with the owner's name, and never with a value.
	activity := request(t, alice.client, "GET", botPath+"/activity", nil, 200)
	for _, secret := range []string{robo.Password, alice.Password, "bots-new-password", "not-my-password", "Robo"} {
		if strings.Contains(string(activity), secret) {
			t.Fatalf("the activity holds %q: %s", secret, activity)
		}
	}
	rows := ownerRows(t, store)
	for _, want := range []string{
		fmt.Sprintf("%s|bot-link|%s||linked", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-link|%s||already linked", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-profile|%s|displayName|saved", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-password|%s||refused", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-password|%s||completed", alice.Username, robo.Username),
	} {
		if !hasRow(rows, want) {
			t.Fatalf("missing audit row %q in %v", want, rows)
		}
	}
	items := decode[Items[storage.OwnerEvent]](t, activity).Items
	if len(items) != 5 || items[len(items)-1].Action != "bot-link" {
		t.Fatal("the activity list is wrong", items)
	}

	// A hand-over moves the bot only when the other account accepts.
	handover := map[string]string{"username": carol.Username, "current": alice.Password}
	offered := decode[BotAccount](t, request(t, alice.client, "POST", botPath+"/handover", handover, 200))
	if offered.Offer == nil || offered.Offer.Username != carol.Username || offered.Owner.ID != alice.Account.ID {
		t.Fatal("the offer isn't shown", offered)
	}
	offers := decode[Items[BotOfferView]](t, request(t, carol.client, "GET", base+"/api/v1/bot-offers", nil, 200))
	if len(offers.Items) != 1 || offers.Items[0].BotID != robo.Account.ID || offers.Items[0].From != alice.Username {
		t.Fatal("the offer isn't listed", offers)
	}
	request(t, carol.client, "GET", botPath, nil, 404)
	taken := decode[BotAccount](t, request(t, carol.client, "POST", base+"/api/v1/bot-offers/"+robo.Account.ID+"/accept", nil, 200))
	if taken.Owner.ID != carol.Account.ID || taken.Owner.Source != storage.BotOwnerFromHandover || taken.Owner.GrantedBy != alice.Username || taken.Offer != nil {
		t.Fatal("the bot didn't move", taken)
	}
	request(t, alice.client, "GET", botPath, nil, 404)
	request(t, alice.client, "PATCH", botPath+"/profile", map[string]any{"displayName": "Mine"}, 404)
	carolActivity := string(request(t, carol.client, "GET", botPath+"/activity", nil, 200))
	if !strings.Contains(carolActivity, `"offered"`) || !strings.Contains(carolActivity, `"accepted"`) {
		t.Fatal("the hand-over isn't in the activity", carolActivity)
	}

	// An offer can be withdrawn by the owner and declined by the other account.
	request(t, carol.client, "POST", botPath+"/handover", map[string]string{"username": alice.Username, "current": carol.Password}, 200)
	request(t, carol.client, "DELETE", botPath+"/handover", nil, 204)
	if offers = decode[Items[BotOfferView]](t, request(t, alice.client, "GET", base+"/api/v1/bot-offers", nil, 200)); len(offers.Items) != 0 {
		t.Fatal("a withdrawn offer is listed", offers)
	}
	request(t, carol.client, "POST", botPath+"/handover", map[string]string{"username": alice.Username, "current": carol.Password}, 200)
	request(t, alice.client, "DELETE", base+"/api/v1/bot-offers/"+robo.Account.ID, nil, 204)
	if again := decode[BotAccount](t, request(t, carol.client, "GET", botPath, nil, 200)); again.Owner.ID != carol.Account.ID || again.Offer != nil {
		t.Fatal("answering an offer changed the owner", again)
	}
	request(t, alice.client, "POST", base+"/api/v1/bot-offers/"+robo.Account.ID+"/accept", nil, 404)

	// Stopping to manage leaves a normal account that anyone with the password can add.
	request(t, carol.client, "DELETE", botPath+"/owner", nil, 204)
	if list = decode[Items[BotAccount]](t, request(t, carol.client, "GET", base+"/api/v1/bots", nil, 200)); len(list.Items) != 0 {
		t.Fatal("a released bot is listed", list)
	}
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": "bots-new-password"}, 200)
	robo.Password = "bots-new-password"
	alice.link(t, base, robo, 200)

	// Deleting a bot is final.
	request(t, alice.client, "DELETE", botPath, map[string]string{"password": "not-my-password"}, 403)
	request(t, alice.client, "DELETE", botPath, map[string]string{"password": alice.Password}, 204)
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 401)
	request(t, cookieClient(), "POST", base+"/api/v1/auth/signup", map[string]string{"username": robo.Username, "password": robo.Password}, 409)
	request(t, alice.client, "GET", botPath, nil, 404)
	rows = ownerRows(t, store)
	for _, want := range []string{
		fmt.Sprintf("%s|bot-delete|%s||refused", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-delete|%s||deleted", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-unlink|%s|owner: %s|released", carol.Username, robo.Username, carol.Username),
		fmt.Sprintf("%s|bot-handover|%s|from: %s|accepted", carol.Username, robo.Username, alice.Username),
		fmt.Sprintf("%s|bot-handover|%s|to: %s|cancelled", carol.Username, robo.Username, alice.Username),
		fmt.Sprintf("%s|bot-handover|%s|from: %s|declined", alice.Username, robo.Username, carol.Username),
	} {
		if !hasRow(rows, want) {
			t.Fatalf("missing audit row %q in %v", want, rows)
		}
	}
}

func TestBotRoutesRefuseEveryoneElse(t *testing.T) {
	_, server, store, _ := botApp(t)
	base := server.URL
	alice := newPerson(t, server, store, false)
	bob := newPerson(t, server, store, false)
	carol := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)
	other := newPerson(t, server, store, false)
	alice.link(t, base, robo, 200)
	botPath := base + "/api/v1/bots/" + robo.Account.ID
	offerPath := base + "/api/v1/bot-offers/" + robo.Account.ID
	before := decode[BotAccount](t, request(t, alice.client, "GET", botPath, nil, 200))

	// Without a session, every bot route answers 401.
	anonymous := http.DefaultClient
	for _, call := range []struct{ method, path string }{
		{"GET", base + "/api/v1/bots"}, {"POST", base + "/api/v1/bots"}, {"GET", botPath}, {"GET", botPath + "/profile"}, {"PATCH", botPath + "/profile"},
		{"POST", botPath + "/password"}, {"GET", botPath + "/activity"}, {"POST", botPath + "/handover"}, {"DELETE", botPath + "/handover"},
		{"DELETE", botPath + "/owner"}, {"DELETE", botPath}, {"POST", botPath + "/uploads"}, {"GET", base + "/api/v1/bot-offers"},
		{"POST", offerPath + "/accept"}, {"DELETE", offerPath}, {"GET", base + "/api/v1/administration/bots"}, {"POST", base + "/api/v1/administration/bots"},
		{"DELETE", base + "/api/v1/administration/bots/" + robo.Account.ID + "/owner"},
	} {
		request(t, anonymous, call.method, call.path, map[string]string{}, 401)
	}

	// A signed-in stranger sees the same 404 as for a bot that doesn't exist.
	pw := map[string]string{"current": bob.Password, "password": "stranger-password"}
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{"GET", botPath, nil}, {"GET", botPath + "/profile", nil}, {"PATCH", botPath + "/profile", map[string]any{"displayName": "Mine"}},
		{"POST", botPath + "/password", pw}, {"GET", botPath + "/activity", nil}, {"POST", botPath + "/handover", map[string]string{"username": carol.Username, "current": bob.Password}},
		{"DELETE", botPath + "/handover", nil}, {"DELETE", botPath + "/owner", nil}, {"DELETE", botPath, map[string]string{"password": bob.Password}},
		{"POST", botPath + "/uploads", nil}, {"POST", offerPath + "/accept", nil}, {"DELETE", offerPath, nil},
		{"GET", base + "/api/v1/bots/nobody", nil},
	} {
		request(t, bob.client, call.method, call.path, call.body, 404)
	}
	after := decode[BotAccount](t, request(t, alice.client, "GET", botPath, nil, 200))
	if after.Owner != before.Owner || after.Offer != nil || after.Profile.DisplayName == "Mine" {
		t.Fatal("a stranger changed the bot", after)
	}
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 200)

	// A bot that has an owner can't be taken with its password.
	request(t, bob.client, "POST", base+"/api/v1/bots", map[string]string{"username": robo.Username, "password": robo.Password}, 409)
	if rows := ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-link|%s||refused: has owner", bob.Username, robo.Username)) {
		t.Fatal("the refusal isn't recorded", rows)
	}
	if now := decode[BotAccount](t, request(t, alice.client, "GET", botPath, nil, 200)); now.Owner != before.Owner {
		t.Fatal("the owner changed")
	}
	// A wrong password is a 403, not a 401, and the caller stays signed in.
	request(t, bob.client, "POST", base+"/api/v1/bots", map[string]string{"username": robo.Username, "password": "wrong-password"}, 403)
	request(t, bob.client, "GET", base+"/api/v1/bootstrap", nil, 200)
	request(t, bob.client, "POST", base+"/api/v1/bots", map[string]string{"username": bob.Username, "password": bob.Password}, 422)

	// A wrong own password stops a password change, a hand-over and a deletion.
	request(t, alice.client, "POST", botPath+"/password", map[string]string{"current": "wrong-password", "password": "bots-new-password"}, 403)
	request(t, alice.client, "POST", botPath+"/handover", map[string]string{"username": carol.Username, "current": "wrong-password"}, 403)
	request(t, alice.client, "DELETE", botPath, map[string]string{"password": "wrong-password"}, 403)
	request(t, alice.client, "DELETE", botPath, map[string]string{}, 422)
	rows := ownerRows(t, store)
	for _, want := range []string{
		fmt.Sprintf("%s|bot-password|%s||refused", alice.Username, robo.Username),
		fmt.Sprintf("%s|bot-handover|%s|to: %s|refused", alice.Username, robo.Username, carol.Username),
		fmt.Sprintf("%s|bot-delete|%s||refused", alice.Username, robo.Username),
	} {
		if !hasRow(rows, want) {
			t.Fatalf("missing audit row %q in %v", want, rows)
		}
	}
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 200)
	request(t, alice.client, "GET", botPath, nil, 200)

	// A hand-over goes to an account that exists, that isn't the owner or the bot, and isn't a bot.
	handover := func(to string, status int) {
		request(t, alice.client, "POST", botPath+"/handover", map[string]string{"username": to, "current": alice.Password}, status)
	}
	handover("nobody-has-this-name", 404)
	handover(alice.Username, 422)
	handover(robo.Username, 422)
	carol.link(t, base, other, 200)
	handover(other.Username, 409)

	// The rules around who can be a bot and who can own one.
	boss := newPerson(t, server, store, false)
	if err := store.GrantOwner(boss.Account.ID, storage.OwnerFromOwner, "test"); err != nil {
		t.Fatal(err)
	}
	bob.link(t, base, boss, 409)
	request(t, robo.client, "POST", base+"/api/v1/bots", map[string]string{"username": bob.Username, "password": bob.Password}, 403)
	bob.link(t, base, carol, 409)
	request(t, boss.client, "POST", base+"/api/v1/administration/owners", map[string]string{"account": robo.Account.ID}, 409)
	if owner, _ := store.IsOwner(robo.Account.ID); owner {
		t.Fatal("a bot became a server owner")
	}

	// Administration is for server owners.
	request(t, bob.client, "GET", base+"/api/v1/administration/bots", nil, 403)
	request(t, bob.client, "POST", base+"/api/v1/administration/bots", map[string]string{"bot": robo.Username, "owner": bob.Username}, 403)
	request(t, bob.client, "DELETE", base+"/api/v1/administration/bots/"+robo.Account.ID+"/owner", nil, 403)
	all := decode[Items[BotAccount]](t, request(t, boss.client, "GET", base+"/api/v1/administration/bots", nil, 200))
	if len(all.Items) != 2 {
		t.Fatal("the administration list is wrong", all)
	}
	request(t, boss.client, "DELETE", base+"/api/v1/administration/bots/"+robo.Account.ID+"/owner?reason=cleanup", nil, 204)
	if rows = ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-unlink|%s|owner: %s; cleanup|removed", boss.Username, robo.Username, alice.Username)) {
		t.Fatal("the removal isn't recorded", rows)
	}
	request(t, alice.client, "GET", botPath, nil, 404)
	request(t, boss.client, "DELETE", base+"/api/v1/administration/bots/"+robo.Account.ID+"/owner", nil, 404)
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 200)
}

func TestBotLinkIsLimitedPerAccount(t *testing.T) {
	_, server, store, _ := botApp(t)
	base := server.URL
	alice := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, false)
	for i := 0; i < 10; i++ {
		request(t, alice.client, "POST", base+"/api/v1/bots", map[string]string{"username": robo.Username, "password": "wrong-password"}, 403)
	}
	// The eleventh try is refused, whatever the password.
	request(t, alice.client, "POST", base+"/api/v1/bots", map[string]string{"username": robo.Username, "password": robo.Password}, 429)
	request(t, alice.client, "GET", base+"/api/v1/bootstrap", nil, 200)
}

func TestServerOwnerAssignsABotOwner(t *testing.T) {
	app, server, store, _ := botApp(t)
	base := server.URL
	boss := newPerson(t, server, store, false)
	if err := store.GrantOwner(boss.Account.ID, storage.OwnerFromOwner, "test"); err != nil {
		t.Fatal(err)
	}
	second := newPerson(t, server, store, false)
	third := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)
	request(t, robo.client, "POST", base+"/api/v1/auth/logout", nil, 204)
	assign := func(bot, owner, reason string, status int) []byte {
		return request(t, boss.client, "POST", base+"/api/v1/administration/bots", map[string]string{"bot": bot, "owner": owner, "reason": reason}, status)
	}
	botPath := base + "/api/v1/bots/" + robo.Account.ID

	// An account nobody is signed in to gets its owner without the bot's password.
	got := decode[BotAccount](t, assign(robo.Username, second.Username, "moving the bot", 200))
	if got.Owner.ID != second.Account.ID || got.Owner.Source != storage.BotOwnerFromAdmin || got.Owner.GrantedBy != boss.Username {
		t.Fatalf("unexpected bot %+v", got)
	}
	if list := decode[Items[BotAccount]](t, request(t, second.client, "GET", base+"/api/v1/bots", nil, 200)); len(list.Items) != 1 {
		t.Fatal("the new owner doesn't list the bot", list)
	}
	request(t, second.client, "PATCH", botPath+"/profile", map[string]any{"displayName": "Assigned"}, 200)
	if rows := ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-assign|%s|owner: %s; moving the bot|assigned", boss.Username, robo.Username, second.Username)) {
		t.Fatal("the assignment isn't recorded", rows)
	}

	// A change of owner takes the bot from the former owner at once.
	got = decode[BotAccount](t, assign(robo.Username, third.Username, "", 200))
	if got.Owner.ID != third.Account.ID {
		t.Fatalf("the owner didn't change %+v", got)
	}
	request(t, second.client, "GET", botPath, nil, 404)
	if rows := ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-assign|%s|owner: %s; was: %s|assigned", boss.Username, robo.Username, third.Username, second.Username)) {
		t.Fatal("the change isn't recorded", rows)
	}

	// A bot can be reassigned while it is signed in, but a plain account that someone uses can't be assigned.
	inUse := newPerson(t, server, store, false)
	assign(inUse.Username, second.Username, "", 409)
	if rows := ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-assign|%s|owner: %s|refused: in use", boss.Username, inUse.Username, second.Username)) {
		t.Fatal("the refusal isn't recorded", rows)
	}
	if managed, _ := store.IsManagedBot(inUse.Account.ID); managed {
		t.Fatal("an account in use became a bot")
	}
	request(t, cookieClient(), "POST", base+"/api/v1/auth/login", map[string]string{"username": robo.Username, "password": robo.Password}, 200)
	assign(robo.Username, second.Username, "", 200)

	// Assigning the owner it already has is recorded as such, not as a new assignment.
	assign(robo.Username, second.Username, "", 200)
	if rows := ownerRows(t, store); !hasRow(rows, fmt.Sprintf("%s|bot-assign|%s|owner: %s|already assigned", boss.Username, robo.Username, second.Username)) {
		t.Fatal("the repeat isn't recorded as one", rows)
	}

	// A passkey counts as use too.
	keyed := newPerson(t, server, store, false)
	sessions, err := store.Sessions(keyed.Account.ID)
	if err != nil || len(sessions) == 0 {
		t.Fatal("no session", err)
	}
	if err = store.AddPasskey(storage.StoredPasskey{ID: "key", Owner: keyed.Account.ID, Name: "Key", CredentialID: []byte("cred"), Credential: []byte("{}")}, sessions[0].ID, 20); err != nil {
		t.Fatal(err)
	}
	request(t, keyed.client, "POST", base+"/api/v1/auth/logout", nil, 204)
	assign(keyed.Username, second.Username, "", 409)

	// The names must exist and obey the rules.
	assign("nobody-has-this-name", second.Username, "", 404)
	assign(robo.Username, "nobody-has-this-name", "", 404)
	assign(robo.Username, robo.Username, "", 422)
	assign(boss.Username, second.Username, "", 409)
	assign(second.Username, third.Username, "", 409)
	request(t, boss.client, "POST", base+"/api/v1/auth/logout", nil, 204)

	// Without registration, a normal account can't create a bot account.
	closed := auth.New(store, auth.Options{Registration: false})
	defer closed.Close()
	noSignUp := httptest.NewServer(New(app.Manager, Options{Store: store, Auth: closed, Files: app.options.Files}).Handler)
	defer noSignUp.Close()
	request(t, third.client, "POST", noSignUp.URL+"/api/v1/bots", map[string]string{"username": "brandnewbot", "password": "brand-new-password"}, 403)
	var bootstrap struct {
		Capabilities struct {
			Bots *model.BotCapability `json:"bots"`
		} `json:"capabilities"`
	}
	canCreate := func(person botPerson, base string) bool {
		t.Helper()
		bootstrap.Capabilities.Bots = nil
		json.Unmarshal(request(t, person.client, "GET", base+"/api/v1/bootstrap", nil, 200), &bootstrap)
		if bootstrap.Capabilities.Bots == nil {
			t.Fatal("an account that can manage bots isn't offered them")
		}
		return bootstrap.Capabilities.Bots.CanCreate
	}
	if canCreate(third, noSignUp.URL) {
		t.Fatal("the capability promises an account that can't be created")
	}

	// A registration key gates a bot's new account like any sign-up, except for a server owner.
	keyRequired := auth.New(store, auth.Options{Registration: true, RegistrationKey: "invite-key", RequireRegistrationKey: true})
	defer keyRequired.Close()
	needsKey := httptest.NewServer(New(app.Manager, Options{Store: store, Auth: keyRequired, Files: app.options.Files}).Handler)
	defer needsKey.Close()
	request(t, third.client, "POST", needsKey.URL+"/api/v1/bots", map[string]string{"username": "brandnewbot", "password": "brand-new-password"}, 403)
	if canCreate(third, needsKey.URL) {
		t.Fatal("a registration key doesn't gate the bot account")
	}
	if _, _, err := store.AccountByUsername("brandnewbot"); err == nil {
		t.Fatal("an account was created without the registration key")
	}
	if err := store.GrantOwner(third.Account.ID, storage.OwnerFromOwner, "test"); err != nil {
		t.Fatal(err)
	}
	if !canCreate(third, needsKey.URL) || !canCreate(third, noSignUp.URL) {
		t.Fatal("a server owner can't create a bot account")
	}
	request(t, third.client, "POST", noSignUp.URL+"/api/v1/bots", map[string]string{"username": "brandnewbot", "password": "brand-new-password"}, 200)
}

func TestBotUploadsBelongToTheBot(t *testing.T) {
	_, server, store, _ := botApp(t)
	base := server.URL
	alice := newPerson(t, server, store, false)
	bob := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)
	alice.link(t, base, robo, 200)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\xff\xff?\x00\x05\xfe\x02\xfe\xa7\x9a\xa0\xa0\x00\x00\x00\x00IEND\xaeB`\x82")
	upload := func(client *http.Client, status int) {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, _ := form.CreateFormFile("file", "banner.png")
		part.Write(png)
		form.Close()
		req, _ := http.NewRequest("POST", base+"/api/v1/bots/"+robo.Account.ID+"/uploads", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("upload answered %d, want %d", response.StatusCode, status)
		}
	}
	upload(bob.client, 404)
	var files int
	if err := store.DB.QueryRow("SELECT count(*) FROM files").Scan(&files); err != nil || files != 0 {
		t.Fatal("a stranger stored a file", files, err)
	}
	upload(alice.client, 201)
	var owner string
	if err := store.DB.QueryRow("SELECT owner FROM files").Scan(&owner); err != nil || owner != robo.Account.ID {
		t.Fatal("the file doesn't belong to the bot", owner, err)
	}
}

func TestWhoisNamesTheBotsOwner(t *testing.T) {
	app, server, store, _ := botApp(t)
	alice := newPerson(t, server, store, true)
	robo := newPerson(t, server, store, false)
	alice.link(t, server.URL, robo, 200)
	ctx := t.Context()
	got := app.managedBy(ctx, alice.Account.ID, "home", robo.Username)
	if got == nil || got.Username != alice.Username {
		t.Fatal("the owner isn't named", got)
	}
	if again := app.managedBy(ctx, alice.Account.ID, "home", strings.ToUpper(robo.Username)); again == nil || again.Username != alice.Username {
		t.Fatal("the lookup is case sensitive", again)
	}
	for name, got := range map[string]*model.BotManager{
		"another network":  app.managedBy(ctx, alice.Account.ID, "elsewhere", robo.Username),
		"an unlinked name": app.managedBy(ctx, alice.Account.ID, "home", alice.Username),
		"no account":       app.managedBy(ctx, alice.Account.ID, "home", ""),
	} {
		if got != nil {
			t.Fatalf("%s names an owner: %+v", name, got)
		}
	}
}

// The operator API refuses a managed bot as a server owner, like the panel does.
func TestOperatorCannotMakeABotAServerOwner(t *testing.T) {
	base, server, store, sessions := botApp(t)
	token := strings.Repeat("ab", 32)
	verifier, _ := admin.NewVerifier(token)
	operator := httptest.NewServer(New(base.Manager, Options{Store: store, Auth: sessions, Files: base.options.Files, Admin: verifier}).Handler)
	defer operator.Close()
	alice := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, false)
	plain := newPerson(t, server, store, false)
	alice.link(t, server.URL, robo, 200)
	grant := func(name string) int {
		t.Helper()
		req, _ := http.NewRequest("PUT", operator.URL+admin.Prefix+"/owners/"+name, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if code := grant(robo.Username); code != 409 {
		t.Fatalf("a managed bot became a server owner: %d", code)
	}
	if owner, _ := store.IsOwner(robo.Account.ID); owner {
		t.Fatal("a managed bot is a server owner")
	}
	events, err := store.AdminEvents(20)
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	for _, event := range events {
		refused = refused || event.Action == "owner-grant" && event.Target == robo.Username && event.Outcome == "refused: bot"
	}
	if !refused {
		t.Fatal("the refusal isn't in the operator log", events)
	}
	if code := grant(plain.Username); code != 200 {
		t.Fatalf("an account that isn't a bot wasn't made an owner: %d", code)
	}
}

// A managed bot is present without an IRCord client; a bot that is released or deleted is not.
func TestManagedBotIsNeverAwayUntilReleased(t *testing.T) {
	app, server, store, _ := botApp(t)
	base := server.URL
	alice := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)
	gone := newPerson(t, server, store, true)
	if app.Manager.AutoAwayDelay(robo.Account.ID) == 0 {
		t.Fatal("an account that isn't a bot never goes away")
	}
	alice.link(t, base, robo, 200)
	alice.link(t, base, gone, 200)
	if app.Manager.AutoAwayDelay(robo.Account.ID) != 0 {
		t.Fatal("a managed bot goes away")
	}
	request(t, alice.client, "DELETE", base+"/api/v1/bots/"+robo.Account.ID+"/owner", nil, 204)
	if app.Manager.AutoAwayDelay(robo.Account.ID) == 0 {
		t.Fatal("a released bot never goes away")
	}
	request(t, alice.client, "DELETE", base+"/api/v1/bots/"+gone.Account.ID, map[string]string{"password": alice.Password}, 204)
}

// Adding a bot brings its connection to the associated IRC server up, even when the account
// had the network off before it became a bot.
func TestLinkingABotConnectsItsHomeNetwork(t *testing.T) {
	app, server, store, _ := botApp(t)
	alice := newPerson(t, server, store, false)
	robo := newPerson(t, server, store, true)
	if network, err := app.Manager.Network(robo.Account.ID, "home"); err != nil || network.Status != "disconnected" {
		t.Fatal("the saved network isn't off", network.Status, err)
	}
	alice.link(t, server.URL, robo, 200)
	eventually := time.Now().Add(5 * time.Second)
	for {
		network, err := app.Manager.Network(robo.Account.ID, "home")
		if err == nil && network.Status != "disconnected" {
			return
		}
		if time.Now().After(eventually) {
			t.Fatal("a managed bot's home network stayed off", network.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
