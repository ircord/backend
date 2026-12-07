// Package channeltag holds the server's channel tag list. Channel operators
// choose tags from this list for their channel; they cannot create tags.
// Tags say what a channel contributes to server-wide views. Sensitivity is a
// separate channel setting (nsfw), never a tag.
//
// The list has the built-in tags and the tags that server owners add. Owner
// tags only filter: they have no view of their own.
package channeltag

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// MaxPerChannel bounds how many tags one channel can carry, and how many tags
// one request can filter by.
const MaxPerChannel = 8

// MaxOwnerTags bounds how many tags server owners can add to the list.
const MaxOwnerTags = 32

// MaxNameLength bounds the display name of an owner tag, in characters.
const MaxNameLength = 32

// Tag is one entry of the server's tag list.
type Tag struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	BuiltIn bool   `json:"-"`
}

// The built-in tags.
const (
	News    = "news"
	Gallery = "gallery"
)

var builtIn = []Tag{{ID: News, BuiltIn: true}, {ID: Gallery, BuiltIn: true}}

var idRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

// reserved IDs would read as a sensitivity or a filter keyword.
var reserved = []string{"nsfw", "sfw", "all", "none"}

// The owner tags currently on the list. edit serializes changes so a read,
// change and save of the stored list cannot interleave.
var (
	mu    sync.RWMutex
	edit  sync.Mutex
	owner []Tag
)

// ValidID reports whether id follows the tag ID rule and is not reserved.
func ValidID(id string) bool {
	if !idRule.MatchString(id) || slices.Contains(reserved, id) || strings.HasPrefix(id, "nsfw-") {
		return false
	}
	return true
}

// List returns the server's tag list in display order: the built-in tags,
// then the owner tags in the order they were added.
func List() []Tag {
	mu.RLock()
	defer mu.RUnlock()
	return append(slices.Clone(builtIn), owner...)
}

// OwnerTags returns the tags server owners added, in the order they were added.
func OwnerTags() []Tag {
	mu.RLock()
	defer mu.RUnlock()
	return slices.Clone(owner)
}

// Known reports whether id is on the server's tag list.
func Known(id string) bool {
	if slices.ContainsFunc(builtIn, func(t Tag) bool { return t.ID == id }) {
		return true
	}
	mu.RLock()
	defer mu.RUnlock()
	return slices.ContainsFunc(owner, func(t Tag) bool { return t.ID == id })
}

// IsBuiltIn reports whether id names a built-in tag.
func IsBuiltIn(id string) bool {
	return slices.ContainsFunc(builtIn, func(t Tag) bool { return t.ID == id })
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

// ErrUnknown reports an ID that is not on the list. ErrBuiltIn reports a
// change to a built-in tag. ErrExists reports an ID that is already on the
// list. Invalid reports a request that breaks a rule; its text is a sentence
// for the user.
var (
	ErrUnknown = errors.New("no such channel tag")
	ErrBuiltIn = errors.New("built-in channel tag")
	ErrExists  = errors.New("channel tag exists")
)

// Invalid is a rejected owner tag, with a sentence for the user.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// CleanName trims a display name and checks it: 1 to MaxNameLength
// characters, at least one visible character, and no control or format
// characters such as zero-width spaces or direction overrides. A name cannot
// read as a built-in tag or a reserved word, for example "News" or "NSFW",
// for the same reason that those IDs are reserved. It returns the trimmed
// name, or an Invalid error.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxNameLength || !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }) ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return "", Invalid("Give the tag a name of 1 to 32 visible characters.")
	}
	if IsBuiltIn(strings.ToLower(name)) || slices.Contains(reserved, strings.ToLower(name)) {
		return "", Invalid("This name belongs to a built-in tag or setting. Choose another name.")
	}
	return name, nil
}

// Decode reads a stored owner tag list. Entries that break a rule, repeat an
// ID or a name, or exceed MaxOwnerTags are dropped, so a damaged value never
// puts an invalid tag on the list. An empty value is an empty list. The error
// reports a value that is not a list, or entries that were dropped; the
// returned list is usable either way.
func Decode(raw string) ([]Tag, error) {
	var stored []Tag
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &stored); err != nil {
			return []Tag{}, fmt.Errorf("the stored channel tag list is not valid JSON: %w", err)
		}
	}
	out := []Tag{}
	for _, t := range stored {
		name, err := CleanName(t.Name)
		if err != nil || !ValidID(t.ID) || IsBuiltIn(t.ID) || len(out) == MaxOwnerTags || slices.ContainsFunc(out, func(o Tag) bool {
			return o.ID == t.ID || strings.EqualFold(o.Name, name)
		}) {
			continue
		}
		out = append(out, Tag{ID: t.ID, Name: name})
	}
	if dropped := len(stored) - len(out); dropped > 0 {
		return out, fmt.Errorf("dropped %d invalid entries from the stored channel tag list", dropped)
	}
	return out, nil
}

// Encode is the stored form of an owner tag list.
func Encode(tags []Tag) string {
	if tags == nil {
		tags = []Tag{}
	}
	raw, _ := json.Marshal(tags)
	return string(raw)
}

// SetOwnerTags replaces the owner tags on the list, for example with the list
// read from storage at startup. Use Add, Rename and Remove for owner changes.
func SetOwnerTags(tags []Tag) {
	edit.Lock()
	defer edit.Unlock()
	clean, _ := Decode(Encode(tags))
	set(clean)
}

func set(tags []Tag) {
	mu.Lock()
	defer mu.Unlock()
	owner = tags
}

// change applies one owner change. save stores the new list; the list in
// memory changes only after save succeeds.
func change(apply func([]Tag) ([]Tag, error), save func(string) error) ([]Tag, error) {
	edit.Lock()
	defer edit.Unlock()
	current := OwnerTags()
	before := Encode(current)
	next, err := apply(current)
	if err != nil {
		return nil, err
	}
	if Encode(next) == before {
		return slices.Clone(next), nil
	}
	if err = save(Encode(next)); err != nil {
		return nil, err
	}
	set(next)
	return slices.Clone(next), nil
}

func nameTaken(tags []Tag, name, except string) bool {
	return slices.ContainsFunc(tags, func(t Tag) bool { return t.ID != except && strings.EqualFold(t.Name, name) })
}

// Add puts a new owner tag on the list. The ID follows ValidID and is not on
// the list yet; the name follows CleanName and no other owner tag has it.
func Add(id, name string, save func(string) error) ([]Tag, error) {
	return change(func(tags []Tag) ([]Tag, error) {
		if !ValidID(id) {
			return nil, Invalid("A tag ID uses 1 to 24 lowercase letters, digits and hyphens, starts with a letter or digit, and is not nsfw, sfw, all, none or nsfw-….")
		}
		if IsBuiltIn(id) || slices.ContainsFunc(tags, func(t Tag) bool { return t.ID == id }) {
			return nil, ErrExists
		}
		clean, err := CleanName(name)
		if err != nil {
			return nil, err
		}
		if nameTaken(tags, clean, "") {
			return nil, Invalid("Another tag already has this name.")
		}
		if len(tags) >= MaxOwnerTags {
			return nil, Invalid("This server already has 32 owner tags. Remove one first.")
		}
		return append(tags, Tag{ID: id, Name: clean}), nil
	}, save)
}

// Rename changes the display name of an owner tag. Its ID, and so every
// channel's use of it, stays the same.
func Rename(id, name string, save func(string) error) ([]Tag, error) {
	return change(func(tags []Tag) ([]Tag, error) {
		if IsBuiltIn(id) {
			return nil, ErrBuiltIn
		}
		i := slices.IndexFunc(tags, func(t Tag) bool { return t.ID == id })
		if i < 0 {
			return nil, ErrUnknown
		}
		clean, err := CleanName(name)
		if err != nil {
			return nil, err
		}
		if nameTaken(tags, clean, id) {
			return nil, Invalid("Another tag already has this name.")
		}
		tags[i].Name = clean
		return tags, nil
	}, save)
}

// Remove takes an owner tag off the list. Removing a tag that is not on the
// list changes nothing and is not an error, so a removal can be retried.
func Remove(id string, save func(string) error) ([]Tag, error) {
	return change(func(tags []Tag) ([]Tag, error) {
		if IsBuiltIn(id) {
			return nil, ErrBuiltIn
		}
		return slices.DeleteFunc(tags, func(t Tag) bool { return t.ID == id }), nil
	}, save)
}
