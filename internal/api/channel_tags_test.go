package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ircord/backend/internal/irc"
	"ircord/backend/internal/model"
)

// The selection parameters reach the link catalog and search over HTTP, with
// the same defaults and validation, and the tag list is account-scoped.
func TestContentSelectionRoutes(t *testing.T) {
	_, server, store, _ := authenticatedApp(t, func(options *irc.Options) {
		if err := options.Store.SaveSharedChannel("irc.example.test:6697/example", "#dev", []byte(`{"nsfw":true}`)); err != nil {
			t.Fatal(err)
		}
	})
	request(t, cookieClient(), "GET", server.URL+"/api/v1/channel-tags", nil, http.StatusUnauthorized)
	alice := cookieClient()
	a := register(t, alice, server.URL)
	for i, name := range []string{"dev", "ops", "art"} {
		conv := model.Conversation{ID: "net_" + name, NetworkID: "net", Kind: "channel", Name: name, Target: "#" + name, MemberIDs: []string{}, MemberModes: map[string]string{}}
		if name != "art" {
			conv.ChannelIdentity = &model.ChannelIdentity{Network: "irc.example.test:6697/example", Channel: "#" + name}
		}
		if _, err := store.Commit(a.Account.ID, "conversation.updated", conv); err != nil {
			t.Fatal(err)
		}
		msg := model.Message{ID: "net:" + name, UpstreamID: name, ConversationID: conv.ID, SenderID: "peer", Kind: "message", Text: "see https://" + name + ".test/page", CreatedAt: time.Unix(int64(1000+i), 0).UTC(), Reactions: []model.Reaction{}}
		if _, err := store.Commit(a.Account.ID, "message.created", msg); err != nil {
			t.Fatal(err)
		}
	}
	links := func(query string) []string {
		t.Helper()
		var page irc.LinkPage
		if err := json.Unmarshal(request(t, alice, "GET", server.URL+"/api/v1/links"+query, nil, http.StatusOK), &page); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, card := range page.Items {
			out = append(out, card.Sources[0].ConversationID)
		}
		slices.Sort(out)
		return out
	}
	search := func(query string) []string {
		t.Helper()
		var page irc.SearchPage
		if err := json.Unmarshal(request(t, alice, "GET", server.URL+"/api/v1/search?q=https"+query, nil, http.StatusOK), &page); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, item := range page.Items {
			out = append(out, item.Message.ConversationID)
		}
		slices.Sort(out)
		return out
	}
	all := []string{"net_art", "net_dev", "net_ops"}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"", all},
		{"&scope=all&sensitive=include", all},
		// net_dev is NSFW and net_art has no known classification.
		{"&sensitive=exclude", []string{"net_ops"}},
		// After a restart no channel has verified live settings until it is
		// joined again, so none takes part in server-wide views yet.
		{"&scope=server", []string{}},
		{"&scope=server&sensitive=include", []string{}},
		{"&channelTag=news&channelTag=gallery", []string{}},
	} {
		if got := links("?" + strings.TrimPrefix(tc.query, "&")); !slices.Equal(got, tc.want) {
			t.Errorf("links %q: %q, want %q", tc.query, got, tc.want)
		}
		if got := search(tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("search %q: %q, want %q", tc.query, got, tc.want)
		}
	}
	for _, query := range []string{"scope=everyone", "sensitive=maybe", "channelTag=food", "channelTag=nsfw", "channelTag=a&channelTag=b&channelTag=c&channelTag=d&channelTag=e&channelTag=f&channelTag=g&channelTag=h&channelTag=i"} {
		request(t, alice, "GET", server.URL+"/api/v1/links?"+query, nil, http.StatusUnprocessableEntity)
		request(t, alice, "GET", server.URL+"/api/v1/search?q=https&"+query, nil, http.StatusUnprocessableEntity)
	}
	var tags ChannelTagList
	if err := json.Unmarshal(request(t, alice, "GET", server.URL+"/api/v1/channel-tags", nil, http.StatusOK), &tags); err != nil {
		t.Fatal(err)
	}
	if len(tags.Tags) != 2 || tags.Tags[0].ID != "news" || tags.Tags[1].ID != "gallery" || !tags.Tags[0].BuiltIn || tags.Tags[0].ConversationIDs == nil || len(tags.Tags[0].ConversationIDs) != 0 {
		t.Fatalf("tag list: %+v", tags)
	}
}

// Against a real IRC server: the hidden state comes from the account's own
// connection, operators tag their channel and choose participation, members
// see both, and a kick takes the channel out of server-wide views at once.
func TestErgoChannelTagsAndServerViews(t *testing.T) {
	address := os.Getenv("IRCORD_ERGO_ADDR")
	if address == "" {
		t.Skip("run make test-integration")
	}
	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	app, server, _, _ := authenticatedApp(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	suffix = suffix[len(suffix)-7:]
	channel := "#tags" + suffix

	type person struct {
		client  *http.Client
		account testAccount
		network irc.Network
		nick    string
	}
	connect := func(prefix string) person {
		p := person{client: cookieClient(), nick: prefix + suffix}
		p.account = register(t, p.client, server.URL)
		json.Unmarshal(request(t, p.client, "POST", server.URL+"/api/v1/networks", map[string]any{"name": "Tags", "host": host, "port": port, "tls": false, "nick": p.nick}, 200), &p.network)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := app.Manager.WaitConnected(ctx, p.account.Account.ID, p.network.ID); err != nil {
			t.Fatal(err)
		}
		return p
	}
	join := func(p person) irc.Conversation {
		var conv irc.Conversation
		json.Unmarshal(request(t, p.client, "POST", server.URL+"/api/v1/conversations", map[string]string{"networkId": p.network.ID, "name": channel}, 200), &conv)
		return conv
	}
	current := func(p person, id string) irc.Conversation {
		for _, v := range app.Manager.Snapshot(p.account.Account.ID).Conversations {
			if v.ID == id {
				return v
			}
		}
		return irc.Conversation{}
	}
	put := func(p person, id string, body any, status int) []byte {
		return request(t, p.client, "PUT", server.URL+"/api/v1/conversations/"+id+"/channel-settings", body, status)
	}
	command := func(p person, id, line string) {
		request(t, p.client, "POST", server.URL+"/api/v1/networks/"+p.network.ID+"/commands", map[string]string{"clientId": id + suffix, "line": line}, 202)
	}
	serverLinks := func(p person, query string) int {
		var page irc.LinkPage
		json.Unmarshal(request(t, p.client, "GET", server.URL+"/api/v1/links?scope=server"+query, nil, 200), &page)
		return len(page.Items)
	}

	op, member := connect("tgo"), connect("tgm")
	opConv := join(op)
	waitAPI(t, func() bool {
		v := current(op, opConv.ID)
		return v.Joined && strings.Contains(v.MemberModes[op.account.Account.ID], "@")
	})
	memberConv := join(member)
	// A new public channel takes part once the mode list arrived.
	waitAPI(t, func() bool {
		return current(op, opConv.ID).InServerViews && current(member, memberConv.ID).InServerViews
	})
	if got := current(member, memberConv.ID).ChannelSettings; got == nil || got.ServerViews != "auto" || got.Tags == nil || len(got.Tags) != 0 {
		t.Fatalf("initial settings: %+v", got)
	}

	put(member, memberConv.ID, map[string]any{"tags": []string{"news"}}, 403)
	put(member, memberConv.ID, map[string]any{"serverViews": "exclude"}, 403)
	put(op, opConv.ID, map[string]any{"tags": []string{"food"}}, 422)
	put(op, opConv.ID, map[string]any{"tags": []string{"nsfw"}}, 422)
	put(op, opConv.ID, map[string]any{"serverViews": "sometimes"}, 422)
	var changed irc.Conversation
	json.Unmarshal(put(op, opConv.ID, map[string]any{"tags": []string{"news", "gallery"}}, 200), &changed)
	if changed.ChannelSettings == nil || !slices.Equal(changed.ChannelSettings.Tags, []string{"gallery", "news"}) || changed.ChannelSettings.UpdatedBy != op.nick {
		t.Fatalf("operator update returned %+v", changed.ChannelSettings)
	}
	waitAPI(t, func() bool {
		got := current(member, memberConv.ID).ChannelSettings
		return got != nil && slices.Equal(got.Tags, []string{"gallery", "news"})
	})
	var tags ChannelTagList
	json.Unmarshal(request(t, member.client, "GET", server.URL+"/api/v1/channel-tags", nil, 200), &tags)
	if !slices.Equal(tags.Tags[0].ConversationIDs, []string{memberConv.ID}) || !slices.Equal(tags.Tags[1].ConversationIDs, []string{memberConv.ID}) {
		t.Fatalf("member's tag list: %+v", tags)
	}

	// The member's stored copy of a link enters the member's server views.
	request(t, op.client, "POST", server.URL+"/api/v1/conversations/"+opConv.ID+"/messages", map[string]any{"clientId": "link" + suffix, "text": "read https://news.example/" + suffix}, 202)
	waitAPI(t, func() bool { return serverLinks(member, "&channelTag=news") == 1 })

	// Secret channels leave server-wide views unless their operators include them.
	command(op, "secret", "MODE "+channel+" +s")
	waitAPI(t, func() bool {
		return !current(op, opConv.ID).InServerViews && !current(member, memberConv.ID).InServerViews
	})
	if n := serverLinks(member, ""); n != 0 {
		t.Fatalf("a secret channel's links stayed in server scope: %d", n)
	}
	put(op, opConv.ID, map[string]string{"serverViews": "include"}, 200)
	waitAPI(t, func() bool { return current(member, memberConv.ID).InServerViews && serverLinks(member, "") == 1 })
	put(op, opConv.ID, map[string]string{"serverViews": "auto"}, 200)
	command(op, "public", "MODE "+channel+" -s")
	waitAPI(t, func() bool { return current(member, memberConv.ID).InServerViews })

	// A kick takes the channel out at once; its own view keeps the history.
	command(op, "kick", "KICK "+channel+" "+member.nick)
	waitAPI(t, func() bool { return !current(member, memberConv.ID).InServerViews })
	if n := serverLinks(member, ""); n != 0 {
		t.Fatalf("a kicked member kept the channel in server scope: %d", n)
	}
	var own irc.LinkPage
	json.Unmarshal(request(t, member.client, "GET", server.URL+"/api/v1/links?conversation="+memberConv.ID, nil, 200), &own)
	if len(own.Items) != 1 {
		t.Fatalf("own view after a kick: %+v", own)
	}
	json.Unmarshal(request(t, member.client, "GET", server.URL+"/api/v1/channel-tags", nil, 200), &tags)
	if len(tags.Tags[0].ConversationIDs) != 0 {
		t.Fatalf("a kicked member still reads the channel's tags: %+v", tags)
	}
}
