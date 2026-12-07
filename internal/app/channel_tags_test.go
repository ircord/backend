package app

import (
	"testing"

	"ircord/backend/internal/channeltag"
	"ircord/backend/internal/storage"
)

// The channel tags that server owners added survive a restart: the server
// puts the saved list back on the tag list when it starts. A damaged saved
// list starts with the entries that can still be read.
func TestSavedChannelTagsAtStart(t *testing.T) {
	t.Cleanup(func() { channeltag.SetOwnerTags(nil) })
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := func() {
		t.Helper()
		channeltag.SetOwnerTags(nil)
		if err := savedChannelTags(t.Context(), store); err != nil {
			t.Fatal(err)
		}
	}
	start()
	if len(channeltag.OwnerTags()) != 0 {
		t.Fatalf("owner tags without a saved list: %+v", channeltag.OwnerTags())
	}
	if err = store.SaveServerSetting(t.Context(), storage.SettingChannelTags, `[{"id":"food","name":"Food"}]`, "alice"); err != nil {
		t.Fatal(err)
	}
	start()
	if !channeltag.Known("food") || channeltag.IsBuiltIn("food") || channeltag.OwnerTags()[0].Name != "Food" {
		t.Fatalf("saved owner tag not on the list after a restart: %+v", channeltag.List())
	}
	if err = store.SaveServerSetting(t.Context(), storage.SettingChannelTags, `[{"id":"food","name":"Food"},{"id":"nsfw","name":"x"}]`, "alice"); err != nil {
		t.Fatal(err)
	}
	start()
	if !channeltag.Known("food") || channeltag.Known("nsfw") {
		t.Fatalf("damaged list at start: %+v", channeltag.List())
	}
}
