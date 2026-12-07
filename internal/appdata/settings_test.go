package appdata

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"ircord/backend/internal/channeltag"
)

// Stored view filters are bounded: valid view names only, at most 20 views,
// and at most 8 distinct tag IDs from the server's list per view, never null.
func TestContentViewsClean(t *testing.T) {
	owner := []channeltag.Tag{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		owner = append(owner, channeltag.Tag{ID: id, Name: "Tag " + id})
	}
	channeltag.SetOwnerTags(owner)
	t.Cleanup(func() { channeltag.SetOwnerTags(nil) })
	views := map[string]ContentView{
		"links":     {ChannelTags: []string{"news", "nsfw", "NSFW", "news", "removed", "gallery", "nsfw-gallery", "a", "b", "c", "d", "e", "f", "g"}, IncludeNSFW: true},
		"gallery":   {},
		"bad name!": {ChannelTags: []string{"news"}},
		"":          {},
	}
	for i := range 30 {
		views[fmt.Sprintf("view%02d", i)] = ContentView{ChannelTags: []string{"news"}}
	}
	clean := ClientPreferences{ContentViews: views}.Clean().ContentViews
	if len(clean) != 20 {
		t.Fatalf("%d views kept, want 20", len(clean))
	}
	for name := range clean {
		if name == "bad name!" || name == "" {
			t.Fatalf("invalid view name %q kept", name)
		}
	}
	// limitMap keeps the first 20 valid names in sorted order.
	links, ok := clean["links"]
	if !ok {
		keys := make([]string, 0, len(clean))
		for k := range clean {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		t.Fatalf("links view dropped; kept %q", keys)
	}
	if want := []string{"news", "gallery", "a", "b", "c", "d", "e", "f"}; !slices.Equal(links.ChannelTags, want) || !links.IncludeNSFW {
		t.Fatalf("links view = %+v, want tags %q", links, want)
	}
	gallery, ok := clean["gallery"]
	if !ok || gallery.ChannelTags == nil || len(gallery.ChannelTags) != 0 || gallery.IncludeNSFW {
		t.Fatalf("gallery view = %+v", gallery)
	}
	// Removing an owner tag drops it from stored views when they are read.
	channeltag.SetOwnerTags(owner[1:])
	if got := (ClientPreferences{ContentViews: map[string]ContentView{"news": {ChannelTags: []string{"a", "b", "news"}}}}).Clean().ContentViews["news"].ChannelTags; !slices.Equal(got, []string{"b", "news"}) {
		t.Fatalf("after removing a, view tags = %q", got)
	}
	raw, _ := json.Marshal(ClientPreferences{}.Clean())
	if !strings.Contains(string(raw), `"contentViews":{}`) {
		t.Fatalf("empty preferences: %s", raw)
	}
	raw, _ = json.Marshal(ClientPreferences{ContentViews: map[string]ContentView{"news": {}}}.Clean())
	if !strings.Contains(string(raw), `"channelTags":[]`) {
		t.Fatalf("a view without tags is not an empty list: %s", raw)
	}
}
