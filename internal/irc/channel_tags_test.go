package irc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lrstanley/girc"
	"ircord/backend/internal/model"
)

// tagChannel joins owner to channel on a local connection that never dials:
// owner has memberModes in the channel, the channel has modes, and known says
// whether the mode list arrived since the join. Accounts on the same netID
// name share one upstream network, so they share channel settings.
func tagChannel(t *testing.T, m *Manager, owner, netID, channel, memberModes, modes string, known bool) Conversation {
	t.Helper()
	w := m.space(owner)
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.connections[netID]
	if c == nil {
		c = &connection{owner: w, manager: m, ctx: context.Background(), nicks: map[string]string{}, config: NetworkConfig{ID: netID, Host: "irc.example.test", Port: 6697, Nick: owner}}
		w.connections[netID] = c
		w.networks[netID] = Network{ID: netID, Host: "irc.example.test", Port: 6697, Nick: owner, ISupport: map[string]string{"NETWORK": "Example"}}
	}
	conv := c.conversation(channel)
	conv.Joined = true
	conv.MemberModes = map[string]string{owner: memberModes}
	setModes(&conv, modes, known)
	c.applyChannelSettings(&conv)
	w.conversations[conv.ID] = conv
	w.emit("conversation.updated", conv)
	if w.storageErr != nil {
		t.Fatal(w.storageErr)
	}
	return conv
}

// setModes records modes as the connection would after the mode list arrived
// (known) or before it did.
func setModes(conv *Conversation, modes string, known bool) {
	conv.Modes, conv.ModesKnown, conv.HiddenModes = modes, known, ""
	if known {
		for _, r := range hiddenModes {
			if strings.ContainsRune(modes, r) {
				conv.HiddenModes += string(r)
			}
		}
	}
}

// changeConversation applies change to owner's conversation as the IRC layer
// would, then re-applies the shared settings and participation.
func changeConversation(t *testing.T, m *Manager, owner, id string, change func(*Conversation)) Conversation {
	t.Helper()
	w := m.space(owner)
	w.mu.Lock()
	defer w.mu.Unlock()
	conv := w.conversations[id]
	change(&conv)
	if c := w.connections[conv.NetworkID]; c != nil && conv.Joined {
		c.applyChannelSettings(&conv)
	} else {
		clearChannelSettings(&conv)
	}
	w.conversations[id] = conv
	w.emit("conversation.updated", conv)
	return conv
}

func postLink(t *testing.T, m *Manager, owner string, conv Conversation, id, text string, at time.Time) {
	t.Helper()
	w := m.space(owner)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emit("message.created", Message{ID: id, UpstreamID: id, ConversationID: conv.ID, SenderID: "peer", Kind: "message", Text: text, CreatedAt: at, Reactions: []Reaction{}})
	if w.storageErr != nil {
		t.Fatal(w.storageErr)
	}
}

func setTags(t *testing.T, m *Manager, owner string, conv Conversation, views string, tags ...string) Conversation {
	t.Helper()
	in := ChannelSettingsInput{Tags: &tags}
	if views != "" {
		in.ServerViews = &views
	}
	updated, err := m.SetChannelSettings(owner, conv.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func status422(err error) bool {
	var service *ServiceError
	return errors.As(err, &service) && service.Status == 422
}

// Frames stored before tags and serverViews existed replay with the current
// schema's defaults, never null or an empty enum value.
func TestLegacyChannelSettingsReplayDefaultsTagsAndServerViews(t *testing.T) {
	f := newInboxFixture(t)
	tagChannel(t, f.m, "alice", "net", "#dev", "@", "nt", true)
	if _, err := f.store.DB.Exec("UPDATE events SET payload=json_remove(payload,'$.data.channelSettings.tags','$.data.channelSettings.serverViews','$.data.inServerViews') WHERE owner=?", "alice"); err != nil {
		t.Fatal(err)
	}
	events, _, valid, stop := f.m.Subscribe("alice", 0)
	stop()
	if !valid {
		t.Fatal("legacy replay was rejected")
	}
	found := false
	for _, event := range events {
		data := string(event.Data)
		if event.Type != "conversation.updated" || !strings.Contains(data, `"channelSettings"`) {
			continue
		}
		found = true
		if !strings.Contains(data, `"tags":[]`) || !strings.Contains(data, `"serverViews":"auto"`) || strings.Contains(data, `"tags":null`) {
			t.Fatalf("legacy settings replayed outside the schema: %s", data)
		}
	}
	if !found {
		t.Fatalf("no replayed channel settings: %+v", events)
	}
}

func TestServerViewsParticipationRule(t *testing.T) {
	settings := func(views string) *ChannelSettings {
		v := defaultChannelSettings()
		v.ServerViews = views
		return &v
	}
	base := Conversation{Kind: "channel", Joined: true, ChannelSettings: settings("auto")}
	setModes(&base, "nt", true)
	cases := []struct {
		name   string
		change func(*Conversation)
		want   bool
	}{
		{"public", func(*Conversation) {}, true},
		{"no modes", func(c *Conversation) { setModes(c, "", true) }, true},
		{"secret", func(c *Conversation) { setModes(c, "nst", true) }, false},
		{"private", func(c *Conversation) { setModes(c, "np", true) }, false},
		{"invite-only", func(c *Conversation) { setModes(c, "int", true) }, false},
		{"keyed", func(c *Conversation) { setModes(c, "knt", true) }, false},
		{"unknown modes", func(c *Conversation) { setModes(c, "", false) }, false},
		{"unknown modes that look public", func(c *Conversation) { setModes(c, "nt", false) }, false},
		{"include hidden", func(c *Conversation) { setModes(c, "s", true); c.ChannelSettings = settings("include") }, true},
		{"include unknown", func(c *Conversation) { c.ModesKnown, c.ChannelSettings = false, settings("include") }, true},
		{"exclude public", func(c *Conversation) { c.ChannelSettings = settings("exclude") }, false},
		{"settings unknown", func(c *Conversation) { c.ChannelSettings = nil }, false},
		{"not joined", func(c *Conversation) { c.Joined = false }, false},
		{"kicked", func(c *Conversation) { c.Kicked = &model.Kick{ByID: "op"} }, false},
		{"party", func(c *Conversation) { c.Party = &model.Party{ID: "p"} }, false},
		{"direct", func(c *Conversation) { c.Kind = "direct" }, false},
		{"include direct", func(c *Conversation) { c.Kind, c.ChannelSettings = "direct", settings("include") }, false},
	}
	for _, tc := range cases {
		conv := base
		tc.change(&conv)
		if got := inServerViews(conv); got != tc.want {
			t.Errorf("%s: inServerViews = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The mode list from the account's own connection is the hidden-state source.
// Until it arrives after our own JOIN, the channel's modes are unknown; later
// mode changes set and clear the hidden modes, including removals.
func TestChannelModeListTrackedPerJoin(t *testing.T) {
	f := newInboxFixture(t)
	conv := tagChannel(t, f.m, "alice", "net", "#dev", "@", "", false)
	if conv.InServerViews {
		t.Fatal("a channel with unknown modes took part in server-wide views")
	}
	c := f.m.space("alice").connections["net"]
	client := girc.New(girc.Config{Server: "fixture", Nick: "alice", User: "alice"})
	state := func() (string, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		v, ok := c.hiddenModes[c.foldUnlocked("#dev")]
		return v, ok
	}
	expect := func(step, hidden string, known bool) {
		t.Helper()
		if got, ok := state(); got != hidden || ok != known {
			t.Fatalf("%s: hidden=%q known=%v, want %q %v", step, got, ok, hidden, known)
		}
	}
	server := &girc.Source{Name: "irc.example.test"}
	self := &girc.Source{Name: "alice", Ident: "alice", Host: "example"}
	op := &girc.Source{Name: "op", Ident: "op", Host: "example"}
	note := func(e girc.Event) { c.noteRosterEvent(client, e) }
	note(girc.Event{Command: "JOIN", Source: self, Params: []string{"#Dev"}})
	expect("after our join", "", false)
	note(girc.Event{Command: "MODE", Source: op, Params: []string{"#dev", "+s"}})
	expect("a change before the mode list", "", false)
	note(girc.Event{Command: girc.RPL_CHANNELMODEIS, Source: server, Params: []string{"alice", "#DEV", "+ntk", "secret"}})
	expect("mode list", "k", true)
	note(girc.Event{Command: "MODE", Source: op, Params: []string{"#dev", "+si-k+o", "*", "bob"}})
	expect("set secret and invite-only, clear the key", "is", true)
	note(girc.Event{Command: "MODE", Source: op, Params: []string{"#dev", "-is+p"}})
	expect("clear secret and invite-only, set private", "p", true)
	note(girc.Event{Command: "MODE", Source: op, Params: []string{"#dev", "-p"}})
	expect("public again", "", true)
	note(girc.Event{Command: "JOIN", Source: &girc.Source{Name: "bob", Ident: "bob", Host: "example"}, Params: []string{"#dev"}})
	expect("another member's join", "", true)
	note(girc.Event{Command: "JOIN", Source: self, Params: []string{"#dev"}})
	expect("our own rejoin", "", false)
	note(girc.Event{Command: girc.RPL_CHANNELMODEIS, Source: server, Params: []string{"alice", "#dev", "+nt"}})
	c.noteRosterEvent(girc.New(girc.Config{Server: "fixture", Nick: "alice", User: "alice"}), girc.Event{Command: "PING", Params: []string{"x"}})
	expect("a new connection attempt", "", false)
}

func TestChannelTagSettingsWriteCheckValidationAndDelivery(t *testing.T) {
	f := newInboxFixture(t)
	op := tagChannel(t, f.m, "alice", "a", "#news", "@", "nt", true)
	member := tagChannel(t, f.m, "bob", "b", "#news", "", "nt", true)
	if got := op.ChannelSettings; got == nil || got.ServerViews != "auto" || got.Tags == nil || len(got.Tags) != 0 || !op.InServerViews {
		t.Fatalf("new channel defaults: %+v, inServerViews=%v", got, op.InServerViews)
	}
	tags := []string{"news"}
	if _, err := f.m.SetChannelSettings("bob", member.ID, ChannelSettingsInput{Tags: &tags}); !errors.Is(err, ErrNotChannelOperator) {
		t.Fatalf("ordinary member tagged the channel: %v", err)
	}
	exclude := "exclude"
	if _, err := f.m.SetChannelSettings("bob", member.ID, ChannelSettingsInput{ServerViews: &exclude}); !errors.Is(err, ErrNotChannelOperator) {
		t.Fatalf("ordinary member changed participation: %v", err)
	}
	if _, err := f.m.SetChannelSettings("bob", op.ID, ChannelSettingsInput{Tags: &tags}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account changed a foreign conversation: %v", err)
	}
	for _, bad := range [][]string{{"food"}, {"nsfw"}, {"news", "nsfw-gallery"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		if _, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &bad}); !status422(err) {
			t.Fatalf("tags %q: %v, want 422", bad, err)
		}
	}
	bogus := "everyone"
	if _, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{ServerViews: &bogus}); err == nil {
		t.Fatal("unknown serverViews value accepted")
	}
	cursor := f.m.Snapshot("bob").Cursor
	both := []string{"news", "gallery", "news"}
	changed, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &both})
	if err != nil || !slices.Equal(changed.ChannelSettings.Tags, []string{"gallery", "news"}) || changed.ChannelSettings.ServerViews != "auto" || changed.ChannelSettings.UpdatedAt == nil {
		t.Fatalf("operator update: %+v, %v", changed.ChannelSettings, err)
	}
	events, _, valid, stop := f.m.Subscribe("bob", cursor)
	stop()
	if !valid || len(events) != 1 || events[0].Type != "conversation.updated" {
		t.Fatalf("member update: %+v", events)
	}
	var delivered Conversation
	if err = json.Unmarshal(events[0].Data, &delivered); err != nil || !slices.Equal(delivered.ChannelSettings.Tags, []string{"gallery", "news"}) || !delivered.InServerViews {
		t.Fatalf("member received %+v, %v", delivered.ChannelSettings, err)
	}
	if !strings.Contains(string(events[0].Data), `"inServerViews":true`) || !strings.Contains(string(events[0].Data), `"serverViews":"auto"`) {
		t.Fatalf("event lacks the new fields: %s", events[0].Data)
	}
	// The same values change nothing: no write, no broadcast.
	stamp := changed.ChannelSettings.UpdatedAt
	again := []string{"news", "gallery"}
	auto := "auto"
	if same, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &again, ServerViews: &auto}); err != nil || !same.ChannelSettings.UpdatedAt.Equal(*stamp) {
		t.Fatalf("unchanged settings were written again: %+v, %v", same.ChannelSettings, err)
	}
	// Omitted fields keep their value; an empty list clears the tags.
	yes := true
	if changed, err = f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{NSFW: &yes, ServerViews: &exclude}); err != nil || len(changed.ChannelSettings.Tags) != 2 || changed.InServerViews {
		t.Fatalf("partial update: %+v inServerViews=%v, %v", changed.ChannelSettings, changed.InServerViews, err)
	}
	if got := f.m.Snapshot("bob").Conversations[0]; got.InServerViews || got.ChannelSettings.ServerViews != "exclude" {
		t.Fatalf("member's participation did not follow: %+v", got)
	}
	none := []string{}
	if changed, err = f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &none}); err != nil || len(changed.ChannelSettings.Tags) != 0 || !changed.ChannelSettings.NSFW || changed.ChannelSettings.ServerViews != "exclude" {
		t.Fatalf("clearing tags: %+v, %v", changed.ChannelSettings, err)
	}
	// Losing operator status between two requests refuses the second one.
	changeConversation(t, f.m, "alice", op.ID, func(c *Conversation) { c.MemberModes = map[string]string{"alice": "+"} })
	if _, err = f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &tags}); !errors.Is(err, ErrNotChannelOperator) {
		t.Fatalf("former operator changed tags: %v", err)
	}
	// A member who leaves keeps no settings and leaves server-wide views.
	public := tagChannel(t, f.m, "bob", "b", "#public", "", "nt", true)
	if public.ChannelSettings == nil || !public.InServerViews {
		t.Fatalf("public channel before leaving: %+v", public)
	}
	gone := changeConversation(t, f.m, "bob", public.ID, func(c *Conversation) { c.Joined = false })
	if gone.ChannelSettings != nil || gone.InServerViews {
		t.Fatalf("former member: %+v", gone)
	}
}

// linkWorld is two accounts on one upstream network. Alice holds several
// channels with stored links; Bob shares #news with her and has history of
// his own that Alice must never see.
type linkWorld struct {
	f                                    *inboxFixture
	news, pics, secret, fresh, lobby, dm Conversation
	// legacy is retained history from before verified channel identities:
	// its classification is unknown.
	legacy           Conversation
	bobNews, bobOnly Conversation
}

func newLinkWorld(t *testing.T) linkWorld {
	f := newInboxFixture(t)
	v := linkWorld{f: f}
	v.news = tagChannel(t, f.m, "alice", "a", "#news", "@", "nt", true)
	v.pics = tagChannel(t, f.m, "alice", "a", "#pics", "@", "nt", true)
	v.secret = tagChannel(t, f.m, "alice", "a", "#secret", "@", "nst", true)
	v.fresh = tagChannel(t, f.m, "alice", "a", "#fresh", "@", "", false)
	v.lobby = tagChannel(t, f.m, "alice", "a", "#lobby", "@", "nt", true)
	v.bobNews = tagChannel(t, f.m, "bob", "b", "#news", "", "nt", true)
	v.bobOnly = tagChannel(t, f.m, "bob", "b", "#bobonly", "@", "nt", true)
	w := f.m.space("alice")
	w.mu.Lock()
	v.dm = Conversation{ID: w.connections["a"].conversationID("peer"), NetworkID: "a", Kind: "direct", Name: "peer", MemberIDs: []string{}, MemberModes: map[string]string{}}
	w.conversations[v.dm.ID] = v.dm
	w.emit("conversation.updated", v.dm)
	v.legacy = w.connections["a"].conversation("#legacy")
	w.mu.Unlock()
	v.news = setTags(t, f.m, "alice", v.news, "", "news")
	v.pics = setTags(t, f.m, "alice", v.pics, "", "gallery")
	yes := true
	if _, err := f.m.SetChannelSettings("alice", v.pics.ID, ChannelSettingsInput{NSFW: &yes}); err != nil {
		t.Fatal(err)
	}
	at := func(i int) time.Time { return time.Unix(int64(5000+i), 0).UTC() }
	postLink(t, f.m, "alice", v.news, "a:news", "read https://news.test/story", at(1))
	postLink(t, f.m, "alice", v.pics, "a:cat", "look https://pics.test/cat.png", at(2))
	postLink(t, f.m, "alice", v.pics, "a:shared1", "same https://shared.test/x", at(3))
	postLink(t, f.m, "alice", v.secret, "a:secret", "psst https://secret.test/s", at(4))
	postLink(t, f.m, "alice", v.fresh, "a:fresh", "new https://fresh.test/f", at(5))
	postLink(t, f.m, "alice", v.lobby, "a:lobby", "hi https://lobby.test/l", at(6))
	postLink(t, f.m, "alice", v.lobby, "a:shared2", "same https://shared.test/x", at(7))
	postLink(t, f.m, "alice", v.dm, "a:dm", "private https://dm.test/d", at(8))
	postLink(t, f.m, "alice", v.legacy, "a:legacy", "old https://legacy.test/o", at(8))
	postLink(t, f.m, "bob", v.bobNews, "b:news", "bob https://bob.test/news", at(9))
	postLink(t, f.m, "bob", v.bobOnly, "b:only", "bob https://bob.test/only", at(10))
	return v
}

func (v linkWorld) links(t *testing.T, owner string, q LinkQuery) map[string]int {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 50
	}
	page, err := v.f.m.Links(owner, q)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, card := range page.Items {
		if card.Count != len(card.Sources) {
			t.Fatalf("%s: count %d with %d sources", card.URL, card.Count, len(card.Sources))
		}
		out[card.Host] = card.Count
	}
	return out
}

func hosts(pairs ...any) map[string]int {
	out := map[string]int{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i].(string)] = pairs[i+1].(int)
	}
	return out
}

func sameHosts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, n := range a {
		if b[k] != n {
			return false
		}
	}
	return true
}

func TestContentSelectionLinks(t *testing.T) {
	v := newLinkWorld(t)
	all := hosts("news.test", 1, "pics.test", 1, "shared.test", 2, "secret.test", 1, "fresh.test", 1, "lobby.test", 1, "legacy.test", 1)
	check := func(name string, q LinkQuery, want map[string]int) {
		t.Helper()
		if got := v.links(t, "alice", q); !sameHosts(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	check("no selection keeps today's result", LinkQuery{}, all)
	check("scope=all, sensitive=include", LinkQuery{Selection: ContentSelection{Scope: "all", Sensitive: "include"}}, all)
	// Server scope: hidden (#secret) and unknown (#fresh) channels drop out,
	// and sensitive sources go by default, also from a mixed card's count.
	check("scope=server", LinkQuery{Selection: ContentSelection{Scope: "server"}}, hosts("news.test", 1, "lobby.test", 1, "shared.test", 1))
	check("scope=server, sensitive=include", LinkQuery{Selection: ContentSelection{Scope: "server", Sensitive: "include"}}, hosts("news.test", 1, "lobby.test", 1, "shared.test", 2, "pics.test", 1))
	check("sensitive=exclude in all scope drops NSFW and unknown classification", LinkQuery{Selection: ContentSelection{Sensitive: "exclude"}}, hosts("news.test", 1, "lobby.test", 1, "shared.test", 1, "secret.test", 1, "fresh.test", 1))
	check("channelTag=gallery", LinkQuery{Selection: ContentSelection{ChannelTags: []string{"gallery"}}}, hosts("pics.test", 1, "shared.test", 1))
	check("channelTag=gallery, sensitive=exclude", LinkQuery{Selection: ContentSelection{ChannelTags: []string{"gallery"}, Sensitive: "exclude"}}, hosts())
	check("channelTag=news, scope=server", LinkQuery{Selection: ContentSelection{Scope: "server", ChannelTags: []string{"news"}}}, hosts("news.test", 1))
	check("several tags", LinkQuery{Selection: ContentSelection{ChannelTags: []string{"news", "gallery"}}}, hosts("news.test", 1, "pics.test", 1, "shared.test", 1))
	check("server scope with kinds (Gallery)", LinkQuery{Kinds: []string{"image", "gif"}, Selection: ContentSelection{Scope: "server", Sensitive: "include", ChannelTags: []string{"gallery"}}}, hosts("pics.test", 1))
	// A channel's own view ignores participation; server scope still applies when asked.
	check("own view of a hidden channel", LinkQuery{Conversations: []string{v.secret.ID}}, hosts("secret.test", 1))
	check("server scope narrows an explicit channel", LinkQuery{Conversations: []string{v.secret.ID, v.news.ID}, Selection: ContentSelection{Scope: "server"}}, hosts("news.test", 1))
	// Bob's history never counts for Alice, even in the channel they share.
	check("bob's view", LinkQuery{}, all)
	if got := v.links(t, "bob", LinkQuery{Selection: ContentSelection{Scope: "server", ChannelTags: []string{"news"}}}); !sameHosts(got, hosts("bob.test", 1)) {
		t.Errorf("bob's tagged news: %v", got)
	}
	// Operators choose participation: include a hidden channel, exclude a public one.
	setTags(t, v.f.m, "alice", v.secret, "include")
	setTags(t, v.f.m, "alice", v.lobby, "exclude")
	check("after include and exclude", LinkQuery{Selection: ContentSelection{Scope: "server"}}, hosts("news.test", 1, "secret.test", 1))
	// The mode list arrives for #fresh: it is public and takes part.
	changeConversation(t, v.f.m, "alice", v.fresh.ID, func(c *Conversation) { setModes(c, "nt", true) })
	check("modes became known", LinkQuery{Selection: ContentSelection{Scope: "server"}}, hosts("news.test", 1, "secret.test", 1, "fresh.test", 1))
	// The channel turns secret: it leaves at the next request.
	changeConversation(t, v.f.m, "alice", v.fresh.ID, func(c *Conversation) { setModes(c, "nst", true) })
	check("channel became secret", LinkQuery{Selection: ContentSelection{Scope: "server"}}, hosts("news.test", 1, "secret.test", 1))
	for _, q := range []ContentSelection{{Scope: "everyone"}, {Sensitive: "maybe"}, {ChannelTags: []string{"food"}}, {ChannelTags: []string{"nsfw"}}, {ChannelTags: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}}} {
		if _, err := v.f.m.Links("alice", LinkQuery{Limit: 10, Selection: q}); !status422(err) {
			t.Errorf("%+v: %v, want 422", q, err)
		}
	}
}

func TestContentSelectionAccessLossAndReclassification(t *testing.T) {
	v := newLinkWorld(t)
	server := LinkQuery{Selection: ContentSelection{Scope: "server"}}
	news := LinkQuery{Selection: ContentSelection{ChannelTags: []string{"news"}}}
	if got := v.links(t, "alice", news); !sameHosts(got, hosts("news.test", 1)) {
		t.Fatalf("tagged news before the kick: %v", got)
	}
	// A kick takes the channel out of server-wide views at once; the
	// channel's own view keeps the stored history.
	w := v.f.m.space("alice")
	c := w.connections["a"]
	c.membership(girc.Event{Command: "KICK", Source: &girc.Source{Name: "op", Ident: "op", Host: "example"}, Params: []string{"#news", "alice", "bye"}})
	if conv := findConversation(t, v.f.m, "alice", "a", "#news"); conv.Kicked == nil || conv.InServerViews {
		t.Fatalf("kicked conversation: %+v", conv)
	}
	if got := v.links(t, "alice", server); got["news.test"] != 0 {
		t.Errorf("kicked channel stayed in server scope: %v", got)
	}
	if got := v.links(t, "alice", news); len(got) != 0 {
		t.Errorf("kicked channel's tags still matched: %v", got)
	}
	if got := v.links(t, "alice", LinkQuery{Conversations: []string{v.news.ID}}); !sameHosts(got, hosts("news.test", 1)) {
		t.Errorf("own view lost stored history after a kick: %v", got)
	}
	if tags, err := v.f.m.ChannelTags("alice"); err != nil || len(tags[0].ConversationIDs) != 0 {
		t.Errorf("tag list still names a kicked channel: %+v, %v", tags, err)
	}
	// Leaving removes the conversation and its content from every view.
	w.mu.Lock()
	delete(w.conversations, v.lobby.ID)
	w.emit("conversation.removed", model.Removal{ID: v.lobby.ID})
	w.mu.Unlock()
	if got := v.links(t, "alice", LinkQuery{}); got["lobby.test"] != 0 || got["shared.test"] != 1 {
		t.Errorf("parted channel stayed: %v", got)
	}
	// Tag and NSFW changes apply to the next page of the same view.
	gallery := LinkQuery{Limit: 1, Selection: ContentSelection{ChannelTags: []string{"gallery"}, Sensitive: "include"}}
	page, err := v.f.m.Links("alice", gallery)
	if err != nil || len(page.Items) != 1 || page.NextCursor == nil {
		t.Fatalf("first gallery page: %+v, %v", page, err)
	}
	setTags(t, v.f.m, "alice", v.pics, "")
	gallery.Cursor = *page.NextCursor
	if page, err = v.f.m.Links("alice", gallery); err != nil || len(page.Items) != 0 {
		t.Fatalf("second page after untagging: %+v, %v", page, err)
	}
	// An account cannot read the tags of a channel it left.
	if ids, err := v.f.m.SelectConversations("bob", nil, ContentSelection{ChannelTags: []string{"news"}}); err != nil || !slices.Equal(ids, []string{v.bobNews.ID}) {
		t.Fatalf("bob's tagged channels: %q, %v", ids, err)
	}
	changeConversation(t, v.f.m, "bob", v.bobNews.ID, func(c *Conversation) { c.Joined = false })
	if ids, err := v.f.m.SelectConversations("bob", nil, ContentSelection{ChannelTags: []string{"news"}}); err != nil || len(ids) != 0 {
		t.Fatalf("former member matched a tag: %q, %v", ids, err)
	}
}

func TestChannelTagListAndSearchSelection(t *testing.T) {
	v := newLinkWorld(t)
	tags, err := v.f.m.ChannelTags("alice")
	if err != nil || len(tags) != 2 || tags[0].ID != "news" || !tags[0].BuiltIn || !slices.Equal(tags[0].ConversationIDs, []string{v.news.ID}) || !slices.Equal(tags[1].ConversationIDs, []string{v.pics.ID}) {
		t.Fatalf("alice's tag list: %+v, %v", tags, err)
	}
	// Bob is in #news too, but the list names only his own conversations.
	if tags, err = v.f.m.ChannelTags("bob"); err != nil || !slices.Equal(tags[0].ConversationIDs, []string{v.bobNews.ID}) || len(tags[1].ConversationIDs) != 0 {
		t.Fatalf("bob's tag list: %+v, %v", tags, err)
	}
	search := func(sel ContentSelection, conversations ...string) []string {
		t.Helper()
		page, err := v.f.m.SearchMessages("alice", SearchQuery{Query: "https", Conversations: conversations, Selection: sel})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, item := range page.Items {
			if !slices.Contains(out, item.Message.ConversationID) {
				out = append(out, item.Message.ConversationID)
			}
		}
		slices.Sort(out)
		return out
	}
	ids := func(convs ...Conversation) []string {
		out := []string{}
		for _, c := range convs {
			out = append(out, c.ID)
		}
		slices.Sort(out)
		return out
	}
	everything := ids(v.news, v.pics, v.secret, v.fresh, v.lobby, v.dm, v.legacy)
	for _, tc := range []struct {
		name string
		sel  ContentSelection
		want []string
	}{
		{"no selection", ContentSelection{}, everything},
		{"scope=server drops hidden, unknown, sensitive and direct", ContentSelection{Scope: "server"}, ids(v.news, v.lobby)},
		{"scope=server, sensitive=include", ContentSelection{Scope: "server", Sensitive: "include"}, ids(v.news, v.lobby, v.pics)},
		{"sensitive=exclude keeps direct messages", ContentSelection{Sensitive: "exclude"}, ids(v.news, v.secret, v.fresh, v.lobby, v.dm)},
		{"channelTag=news", ContentSelection{ChannelTags: []string{"news"}}, ids(v.news)},
	} {
		got := search(tc.sel)
		if !slices.Equal(got, tc.want) {
			t.Errorf("search %s: %q, want %q", tc.name, got, tc.want)
		}
		// HTTP parameters and a direct call of the selection agree.
		selected, err := v.f.m.SelectConversations("alice", nil, tc.sel)
		if err != nil || !slices.Equal(selected, tc.want) {
			t.Errorf("select %s: %q, %v, want %q", tc.name, selected, err, tc.want)
		}
	}
	if got := search(ContentSelection{Scope: "server"}, v.secret.ID, v.news.ID); !slices.Equal(got, ids(v.news)) {
		t.Errorf("server scope over explicit conversations: %q", got)
	}
	if _, err := v.f.m.SearchMessages("alice", SearchQuery{Query: "https", Selection: ContentSelection{ChannelTags: []string{"food"}}}); err == nil {
		t.Error("unknown tag accepted by search")
	}
	// A tag filter alone is enough to search without text.
	if page, err := v.f.m.SearchMessages("alice", SearchQuery{Selection: ContentSelection{ChannelTags: []string{"news"}}}); err != nil || len(page.Items) != 1 {
		t.Errorf("tag-only search: %+v, %v", page.Items, err)
	}
	// A cursor belongs to its selection.
	page, err := v.f.m.SearchMessages("alice", SearchQuery{Query: "https", Limit: 1, Selection: ContentSelection{Scope: "server"}})
	if err != nil || page.NextCursor == nil {
		t.Fatalf("first page: %+v, %v", page, err)
	}
	if _, err = v.f.m.SearchMessages("alice", SearchQuery{Query: "https", Limit: 1, Cursor: *page.NextCursor}); err == nil {
		t.Error("a server-scope cursor continued an unscoped search")
	}
	if _, err = v.f.m.SearchMessages("alice", SearchQuery{Query: "https", Limit: 1, Cursor: *page.NextCursor, Selection: ContentSelection{Scope: "server", Sensitive: "exclude"}}); err != nil {
		t.Errorf("the same selection with explicit defaults rejected its cursor: %v", err)
	}
}
