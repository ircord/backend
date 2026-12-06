// Package channeltag holds the server's channel tag list. Channel operators
// choose tags from this list for their channel; they cannot create tags.
// Tags say what a channel contributes to server-wide views. Sensitivity is a
// separate channel setting (nsfw), never a tag.
package channeltag

import (
	"regexp"
	"slices"
	"strings"
)

// MaxPerChannel bounds how many tags one channel can carry, and how many tags
// one request can filter by.
const MaxPerChannel = 8

// Tag is one entry of the server's tag list.
type Tag struct {
	ID      string
	BuiltIn bool
}

// The built-in tags.
const (
	News    = "news"
	Gallery = "gallery"
)

var idRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

// reserved IDs would read as a sensitivity or a filter keyword.
var reserved = []string{"nsfw", "sfw", "all", "none"}

// ValidID reports whether id follows the tag ID rule and is not reserved.
func ValidID(id string) bool {
	if !idRule.MatchString(id) || slices.Contains(reserved, id) || strings.HasPrefix(id, "nsfw-") {
		return false
	}
	return true
}

// List returns the server's tag list in display order.
func List() []Tag {
	return []Tag{{ID: News, BuiltIn: true}, {ID: Gallery, BuiltIn: true}}
}

// Known reports whether id is on the server's tag list.
func Known(id string) bool {
	return slices.ContainsFunc(List(), func(t Tag) bool { return t.ID == id })
}

// Normalize sorts and deduplicates tags and drops any that are not on the
// list, so a tag that leaves the list stops being returned for every channel.
// The result is never nil.
func Normalize(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, id := range tags {
		if Known(id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	if len(out) > MaxPerChannel {
		out = out[:MaxPerChannel]
	}
	return out
}

// Check validates a requested tag set: at most MaxPerChannel distinct tags,
// each on the list. It returns a sentence for the user, or "".
func Check(tags []string) string {
	distinct := slices.Compact(slices.Sorted(slices.Values(tags)))
	if len(distinct) > MaxPerChannel {
		return "Choose at most 8 channel tags."
	}
	for _, id := range distinct {
		if !Known(id) {
			return "This server has no such channel tag. Choose a tag from the server's tag list."
		}
	}
	return ""
}
