package channeltag

import (
	"slices"
	"strings"
	"testing"
)

func TestIDRuleAndReservedNames(t *testing.T) {
	for _, id := range []string{"news", "gallery", "a", "0day", "dev-tools", strings.Repeat("a", 24)} {
		if !ValidID(id) {
			t.Errorf("%q rejected", id)
		}
	}
	for _, id := range []string{"", "News", "-news", "news_feed", "news feed", strings.Repeat("a", 25), "nsfw", "sfw", "all", "none", "nsfw-gallery", "ünicode"} {
		if ValidID(id) {
			t.Errorf("%q accepted", id)
		}
	}
	for _, tag := range List() {
		if !ValidID(tag.ID) || !tag.BuiltIn {
			t.Errorf("built-in tag %+v breaks the rule", tag)
		}
	}
}

func TestCheckAndNormalize(t *testing.T) {
	if Check([]string{"news", "gallery", "news"}) != "" || Check(nil) != "" {
		t.Fatal("known tags rejected")
	}
	for _, tags := range [][]string{{"food"}, {"nsfw"}, {"news", "NEWS"}} {
		if Check(tags) == "" {
			t.Errorf("%q accepted", tags)
		}
	}
	nine := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	if !strings.Contains(Check(nine), "8") {
		t.Fatal("nine distinct tags accepted")
	}
	got := Normalize([]string{"news", "food", "gallery", "news"})
	if !slices.Equal(got, []string{"gallery", "news"}) {
		t.Fatalf("normalize = %q", got)
	}
	if got := Normalize(nil); got == nil || len(got) != 0 {
		t.Fatalf("normalize(nil) = %#v, want an empty list", got)
	}
}
