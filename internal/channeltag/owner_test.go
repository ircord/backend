package channeltag

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func ownerIDs() []string {
	out := []string{}
	for _, t := range List() {
		out = append(out, t.ID)
	}
	return out
}

// Owners add, rename and remove tags under the same ID rule as the built-in
// tags; the list changes only after the new list is saved.
func TestOwnerTagRules(t *testing.T) {
	t.Cleanup(func() { SetOwnerTags(nil) })
	saved := ""
	save := func(v string) error { saved = v; return nil }

	if _, err := Add("food", " Food ", save); err != nil {
		t.Fatal(err)
	}
	if !Known("food") || IsBuiltIn("food") || !slices.Equal(ownerIDs(), []string{"news", "gallery", "food"}) || saved != `[{"id":"food","name":"Food"}]` {
		t.Fatalf("after adding food: %q, saved %s", ownerIDs(), saved)
	}
	if Check([]string{"food", "news"}) != "" || !slices.Equal(Normalize([]string{"news", "food"}), []string{"food", "news"}) {
		t.Fatal("an owner tag is not usable on a channel")
	}
	var invalid Invalid
	for _, tc := range []struct{ id, name string }{
		{"Food", "x"}, {"nsfw", "x"}, {"nsfw-art", "x"}, {"all", "x"}, {"none", "x"}, {"sfw", "x"}, {"-art", "x"}, {strings.Repeat("a", 25), "x"},
		{"art", ""}, {"art", "   "}, {"art", strings.Repeat("ä", 33)}, {"art", "bad\nname"}, {"art", "FOOD"},
	} {
		if _, err := Add(tc.id, tc.name, save); !errors.As(err, &invalid) {
			t.Errorf("Add(%q, %q) = %v, want a rule sentence", tc.id, tc.name, err)
		}
	}
	for _, id := range []string{"food", "news", "gallery"} {
		if _, err := Add(id, "Other", save); !errors.Is(err, ErrExists) {
			t.Errorf("Add(%q) = %v, want ErrExists", id, err)
		}
	}

	if _, err := Rename("food", "Cooking", save); err != nil || OwnerTags()[0].Name != "Cooking" {
		t.Fatalf("rename: %+v, %v", OwnerTags(), err)
	}
	if _, err := Rename("news", "Headlines", save); !errors.Is(err, ErrBuiltIn) {
		t.Fatalf("renamed a built-in tag: %v", err)
	}
	if _, err := Rename("drinks", "Drinks", save); !errors.Is(err, ErrUnknown) {
		t.Fatalf("renamed a missing tag: %v", err)
	}
	if _, err := Add("drinks", "Drinks", save); err != nil {
		t.Fatal(err)
	}
	if _, err := Rename("drinks", "cooking", save); !errors.As(err, &invalid) {
		t.Fatalf("two tags share a name: %v", err)
	}
	// Renaming to the same name, in another case, is fine.
	if _, err := Rename("drinks", "DRINKS", save); err != nil {
		t.Fatal(err)
	}

	// A failed save leaves the list as it was.
	if _, err := Add("art", "Art", func(string) error { return errors.New("disk full") }); err == nil || Known("art") {
		t.Fatalf("unsaved tag on the list: %v", err)
	}

	if _, err := Remove("gallery", save); !errors.Is(err, ErrBuiltIn) {
		t.Fatalf("removed a built-in tag: %v", err)
	}
	if _, err := Remove("food", save); err != nil || Known("food") || Check([]string{"food"}) == "" || len(Normalize([]string{"food", "news"})) != 1 {
		t.Fatalf("removed tag still on the list: %q, %v", ownerIDs(), err)
	}
	// Removing again changes nothing and does not save.
	saved = "untouched"
	if _, err := Remove("food", save); err != nil || saved != "untouched" {
		t.Fatalf("second removal: %v, saved %s", err, saved)
	}
}

func TestOwnerTagLimit(t *testing.T) {
	t.Cleanup(func() { SetOwnerTags(nil) })
	save := func(string) error { return nil }
	for i := range MaxOwnerTags {
		if _, err := Add("t"+strconv.Itoa(i), "Tag "+strconv.Itoa(i), save); err != nil {
			t.Fatal(err)
		}
	}
	var invalid Invalid
	if _, err := Add("one-more", "One more", save); !errors.As(err, &invalid) || !strings.Contains(err.Error(), "32") {
		t.Fatalf("tag beyond the limit: %v", err)
	}
}

// A damaged stored value never puts an invalid tag on the list.
func TestDecodeDropsDamagedEntries(t *testing.T) {
	got := Decode(`[{"id":"food","name":"Food"},{"id":"food","name":"Again"},{"id":"news","name":"News"},{"id":"nsfw","name":"x"},{"id":"art","name":""},{"id":"fun","name":"FOOD"},{"id":"pets","name":" Pets "}]`)
	if want := []Tag{{ID: "food", Name: "Food"}, {ID: "pets", Name: "Pets"}}; !slices.Equal(got, want) {
		t.Fatalf("decode = %+v, want %+v", got, want)
	}
	if got := Decode("not json"); got == nil || len(got) != 0 {
		t.Fatalf("decode of junk = %#v", got)
	}
	if got := Decode(""); got == nil || len(got) != 0 {
		t.Fatalf("decode of nothing = %#v", got)
	}
}
