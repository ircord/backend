package api

import (
	"encoding/json"
	"strings"
	"testing"

	"ircord/backend/internal/channeltag"
	"ircord/backend/internal/irc"
	"ircord/backend/internal/storage"
)

// Only server owners change the tag list. An owner tag appears in the public
// tag list with its name; removing it takes it off the list and off every
// stored channel.
func TestOwnersManageChannelTags(t *testing.T) {
	t.Cleanup(func() { channeltag.SetOwnerTags(nil) })
	_, server, store, _ := authenticatedApp(t, func(options *irc.Options) {
		if err := options.Store.SaveSharedChannel("irc.example.test:6697/example", "#kitchen", []byte(`{"tags":["food","news"]}`)); err != nil {
			t.Fatal(err)
		}
	})
	ownerClient, otherClient := cookieClient(), cookieClient()
	owner := register(t, ownerClient, server.URL)
	register(t, otherClient, server.URL)
	base := server.URL + administrationPrefix + "/channel-tags"
	add := map[string]string{"id": "food", "name": "Food"}

	// Only owners read or change the list.
	request(t, cookieClient(), "GET", base, nil, 401)
	request(t, cookieClient(), "POST", base, add, 401)
	request(t, ownerClient, "GET", base, nil, 403)
	request(t, ownerClient, "POST", base, add, 403)
	if err := store.GrantOwner(owner.Account.ID, storage.OwnerFromOperator, "operator"); err != nil {
		t.Fatal(err)
	}
	request(t, otherClient, "GET", base, nil, 403)
	request(t, otherClient, "POST", base, add, 403)
	request(t, otherClient, "PATCH", base+"/news", map[string]string{"name": "x"}, 403)
	request(t, otherClient, "DELETE", base+"/news", nil, 403)
	if channeltag.Known("food") {
		t.Fatal("a refused request changed the list")
	}

	list := func(raw []byte) AdminChannelTags {
		t.Helper()
		var out AdminChannelTags
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	created := list(request(t, ownerClient, "POST", base, add, 201))
	if len(created.Tags) != 3 || created.MaxOwner != 32 {
		t.Fatalf("after adding food: %+v", created)
	}
	// The stored row named food from an earlier, interrupted removal. A new
	// food tag starts on no channel, and the row loses the old ID.
	if food := created.Tags[2]; food.ID != "food" || food.Name != "Food" || food.BuiltIn || food.Channels != 0 || !created.Tags[0].BuiltIn || created.Tags[0].Channels != 1 {
		t.Fatalf("tag list: %+v", created.Tags)
	}
	if rows, err := store.SharedChannels(); err != nil || len(rows) != 1 || strings.Contains(string(rows[0].Payload), "food") {
		t.Fatalf("stored channel after adding: %+v, %v", rows, err)
	}
	if saved, err := store.ServerSetting(t.Context(), storage.SettingChannelTags); err != nil || saved.Value != `[{"id":"food","name":"Food"}]` || saved.UpdatedBy != owner.Username {
		t.Fatalf("saved list: %+v, %v", saved, err)
	}

	request(t, ownerClient, "POST", base, add, 409)
	request(t, ownerClient, "POST", base, map[string]string{"id": "news", "name": "Headlines"}, 409)
	for _, bad := range []map[string]string{{"id": "nsfw", "name": "x"}, {"id": "nsfw-art", "name": "x"}, {"id": "Art", "name": "x"}, {"id": "art", "name": "FOOD"}, {"id": "art", "name": " "}} {
		request(t, ownerClient, "POST", base, bad, 422)
	}

	renamed := list(request(t, ownerClient, "PATCH", base+"/food", map[string]string{"name": "Cooking"}, 200))
	if renamed.Tags[2].Name != "Cooking" {
		t.Fatalf("after renaming: %+v", renamed.Tags)
	}
	request(t, ownerClient, "PATCH", base+"/news", map[string]string{"name": "Headlines"}, 409)
	request(t, ownerClient, "PATCH", base+"/drinks", map[string]string{"name": "Drinks"}, 404)

	// Every account sees the owner tag, with its name, in the public list.
	var public ChannelTagList
	if err := json.Unmarshal(request(t, otherClient, "GET", server.URL+"/api/v1/channel-tags", nil, 200), &public); err != nil {
		t.Fatal(err)
	}
	if len(public.Tags) != 3 || public.Tags[2].ID != "food" || public.Tags[2].Name != "Cooking" || public.Tags[2].BuiltIn || public.Tags[0].Name != "" {
		t.Fatalf("public tag list: %+v", public.Tags)
	}

	// A channel's operators choose food; removal takes it off the stored row.
	if err := store.SaveSharedChannel("irc.example.test:6697/example", "#kitchen", []byte(`{"tags":["food","news"]}`)); err != nil {
		t.Fatal(err)
	}
	request(t, ownerClient, "DELETE", base+"/gallery", nil, 409)
	removed := list(request(t, ownerClient, "DELETE", base+"/food", nil, 200))
	if len(removed.Tags) != 2 || removed.Tags[0].Channels != 1 {
		t.Fatalf("after removing: %+v", removed.Tags)
	}
	rows, err := store.SharedChannels()
	if err != nil || len(rows) != 1 || strings.Contains(string(rows[0].Payload), "food") || !strings.Contains(string(rows[0].Payload), "news") {
		t.Fatalf("stored channel after removal: %+v, %v", rows, err)
	}
	if err := json.Unmarshal(request(t, otherClient, "GET", server.URL+"/api/v1/channel-tags", nil, 200), &public); err != nil || len(public.Tags) != 2 {
		t.Fatalf("public list after removal: %+v, %v", public.Tags, err)
	}
	request(t, otherClient, "GET", server.URL+"/api/v1/links?channelTag=food", nil, 422)
	// Removing it again succeeds without a change, so a failed removal can be retried.
	request(t, ownerClient, "DELETE", base+"/food", nil, 200)
	if saved, err := store.ServerSetting(t.Context(), storage.SettingChannelTags); err != nil || saved.Value != `[]` {
		t.Fatalf("saved list after removal: %+v, %v", saved, err)
	}
}
