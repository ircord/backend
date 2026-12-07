package irc

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"ircord/backend/internal/channeltag"
)

// A tag that server owners add works like a built-in one for operators,
// members, filters and the tag list. Removing it takes it off every channel
// for good: the stored settings lose it, members receive the change, and
// adding the same ID again does not bring it back.
func TestOwnerTagUseAndRemoval(t *testing.T) {
	t.Cleanup(func() { channeltag.SetOwnerTags(nil) })
	save := func(string) error { return nil }
	f := newInboxFixture(t)
	op := tagChannel(t, f.m, "alice", "a", "#food", "@", "nt", true)
	member := tagChannel(t, f.m, "bob", "b", "#food", "", "nt", true)

	food := []string{"food", "news"}
	if _, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &food}); !status422(err) {
		t.Fatalf("tag before it is on the list: %v", err)
	}
	if _, err := channeltag.Add("food", "Food", save); err != nil {
		t.Fatal(err)
	}
	changed, err := f.m.SetChannelSettings("alice", op.ID, ChannelSettingsInput{Tags: &food})
	if err != nil || !slices.Equal(changed.ChannelSettings.Tags, []string{"food", "news"}) {
		t.Fatalf("operator chose an owner tag: %+v, %v", changed.ChannelSettings, err)
	}
	tags, err := f.m.ChannelTags("bob")
	if err != nil || len(tags) != 3 || tags[2].ID != "food" || tags[2].Name != "Food" || tags[2].BuiltIn || !slices.Equal(tags[2].ConversationIDs, []string{member.ID}) {
		t.Fatalf("bob's tag list: %+v, %v", tags, err)
	}
	if selected, err := f.m.SelectConversations("bob", nil, ContentSelection{ChannelTags: []string{"food"}}); err != nil || !slices.Equal(selected, []string{member.ID}) {
		t.Fatalf("channelTag=food: %q, %v", selected, err)
	}
	if counts, err := f.m.ChannelTagCounts(); err != nil || counts["food"] != 1 || counts["news"] != 1 {
		t.Fatalf("counts: %v, %v", counts, err)
	}
	stamp := changed.ChannelSettings.UpdatedAt

	cursor := f.m.Snapshot("bob").Cursor
	if _, err = channeltag.Remove("food", save); err != nil {
		t.Fatal(err)
	}
	if err = f.m.PruneChannelTags(); err != nil {
		t.Fatal(err)
	}
	events, _, valid, stop := f.m.Subscribe("bob", cursor)
	stop()
	if !valid || len(events) != 1 || events[0].Type != "conversation.updated" {
		t.Fatalf("member update after removal: %+v", events)
	}
	var delivered Conversation
	if err = json.Unmarshal(events[0].Data, &delivered); err != nil || !slices.Equal(delivered.ChannelSettings.Tags, []string{"news"}) || !delivered.ChannelSettings.UpdatedAt.Equal(*stamp) {
		t.Fatalf("member received %+v, %v", delivered.ChannelSettings, err)
	}
	rows, err := f.store.SharedChannels()
	if err != nil || len(rows) != 1 || strings.Contains(string(rows[0].Payload), "food") {
		t.Fatalf("stored settings after removal: %+v, %v", rows, err)
	}
	if tags, _ = f.m.ChannelTags("alice"); len(tags) != 2 {
		t.Fatalf("removed tag still listed: %+v", tags)
	}
	if _, err := f.m.SelectConversations("alice", nil, ContentSelection{ChannelTags: []string{"food"}}); !status422(err) {
		t.Fatalf("filter by a removed tag: %v", err)
	}
	// A second prune finds nothing left to change.
	cursor = f.m.Snapshot("bob").Cursor
	if err = f.m.PruneChannelTags(); err != nil {
		t.Fatal(err)
	}
	if events, _, _, stop = f.m.Subscribe("bob", cursor); len(events) != 0 {
		t.Fatalf("second prune sent %+v", events)
	}
	stop()

	// The same ID added again starts on no channel.
	if _, err = channeltag.Add("food", "Food", save); err != nil {
		t.Fatal(err)
	}
	if counts, _ := f.m.ChannelTagCounts(); counts["food"] != 0 {
		t.Fatalf("removed tag came back: %v", counts)
	}
	for _, conv := range f.m.Snapshot("alice").Conversations {
		if conv.ID == op.ID && !slices.Equal(conv.ChannelSettings.Tags, []string{"news"}) {
			t.Fatalf("alice's channel tags after re-adding: %q", conv.ChannelSettings.Tags)
		}
	}
}

// A row that an interrupted removal left with an unknown tag is cleaned by
// the next prune, even after a restart loaded the row without the tag.
func TestPruneCleansStoredRows(t *testing.T) {
	f := newInboxFixture(t)
	if err := f.store.SaveSharedChannel("irc.example.test:6697/example", "#old", []byte(`{"tags":["gone","news"],"nsfw":true,"updatedBy":"op"}`)); err != nil {
		t.Fatal(err)
	}
	if err := f.m.PruneChannelTags(); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.SharedChannels()
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	var stored ChannelSettings
	if err = json.Unmarshal(rows[0].Payload, &stored); err != nil || !slices.Equal(stored.Tags, []string{"news"}) || !stored.NSFW || stored.UpdatedBy != "op" {
		t.Fatalf("pruned row: %s, %v", rows[0].Payload, err)
	}
	if counts, err := f.m.ChannelTagCounts(); err != nil || counts["gone"] != 0 || counts["news"] != 1 {
		t.Fatalf("counts after prune: %v, %v", counts, err)
	}
}
