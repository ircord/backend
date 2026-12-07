package irc

import (
	"slices"

	"ircord/backend/internal/channeltag"
)

// ContentSelection narrows a listing across the account's conversations, such
// as the link catalog or message search, by server-wide view participation,
// channel tags and sensitivity. The zero value keeps every conversation, so a
// client that sends none of these parameters gets the same result as before.
type ContentSelection struct {
	// Scope is "all" (the default) or "server": only channels that take part
	// in server-wide views (see inServerViews).
	Scope string
	// ChannelTags keeps joined channels that carry one of these tags.
	ChannelTags []string
	// Sensitive is "include" or "exclude": exclude drops channels marked NSFW
	// and channels whose classification is unknown. It defaults to exclude in
	// server scope and to include otherwise.
	Sensitive string
}

// normal validates the selection and fills in its defaults. Errors are
// sentences for the user, sent with status 422.
func (s ContentSelection) normal() (ContentSelection, error) {
	switch s.Scope {
	case "", "all":
		s.Scope = "all"
	case "server":
	default:
		return s, serviceError(422, "scope must be all or server.")
	}
	switch s.Sensitive {
	case "":
		s.Sensitive = "include"
		if s.Scope == "server" {
			s.Sensitive = "exclude"
		}
	case "include", "exclude":
	default:
		return s, serviceError(422, "sensitive must be include or exclude.")
	}
	if detail := channeltag.Check(s.ChannelTags); detail != "" {
		return s, serviceError(422, detail)
	}
	s.ChannelTags = slices.Compact(slices.Sorted(slices.Values(s.ChannelTags)))
	return s, nil
}

// narrows reports whether a normal selection can leave conversations out.
func (s ContentSelection) narrows() bool {
	return s.Scope == "server" || len(s.ChannelTags) > 0 || s.Sensitive == "exclude"
}

// SelectConversations is the selection of server-wide views: it turns the
// selection into the account's own conversation IDs that a listing may read.
// With explicit IDs it keeps the subset of those that match; without, it
// considers every conversation the account holds. The link catalog and search
// call the same function, so their results follow one policy.
func (m *Manager) SelectConversations(owner string, explicit []string, sel ContentSelection) ([]string, error) {
	sel, err := sel.normal()
	if err != nil {
		return nil, err
	}
	w := m.space(owner)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.deleted {
		return nil, ErrNotFound
	}
	for _, id := range explicit {
		if _, ok := w.conversations[id]; !ok || m.partyAccess(owner, id) != nil {
			return nil, ErrNotFound
		}
	}
	return m.selectLocked(w, owner, explicit, sel), nil
}

// selectLocked applies a normal selection. Without candidates it considers
// every conversation of the workspace the account can still open. The result
// is sorted and never nil. Callers hold w.mu and have checked the candidates.
func (m *Manager) selectLocked(w *workspace, owner string, candidates []string, sel ContentSelection) []string {
	checked := len(candidates) > 0
	if !checked {
		for id := range w.conversations {
			candidates = append(candidates, id)
		}
	}
	out := []string{}
	seen := make(map[string]bool, len(candidates))
	for _, id := range candidates {
		conv, ok := w.conversations[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		if sel.Scope == "server" && !inServerViews(conv) {
			continue
		}
		if len(sel.ChannelTags) > 0 && !slices.ContainsFunc(joinedChannelTags(conv), func(tag string) bool { return slices.Contains(sel.ChannelTags, tag) }) {
			continue
		}
		// Sensitivity is a channel classification; direct messages and
		// parties have none and stay in.
		if sel.Sensitive == "exclude" && conv.Kind == "channel" && conv.Party == nil {
			if nsfw, known := m.channelNSFWLocked(w, conv); nsfw || !known {
				continue
			}
		}
		if !checked && m.partyAccess(owner, id) != nil {
			continue
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// joinedChannelTags returns the tags of a channel the account is joined to.
// A channel the account left, or was kicked from, shows it no tags.
func joinedChannelTags(conv Conversation) []string {
	if conv.Kind != "channel" || conv.Party != nil || !conv.Joined || conv.Kicked != nil || conv.ChannelSettings == nil {
		return nil
	}
	return channeltag.Normalize(conv.ChannelSettings.Tags)
}

// ChannelTagUse is one tag of the server's tag list with the account's joined
// channels that carry it.
type ChannelTagUse struct {
	ID              string   `json:"id" pattern:"^[a-z0-9][a-z0-9-]{0,23}$" doc:"Stable tag ID. Clients translate the names of built-in tags."`
	Name            string   `json:"name,omitempty" maxLength:"32" doc:"The name a server owner gave the tag. Built-in tags have none; clients translate them by ID."`
	BuiltIn         bool     `json:"builtIn" doc:"The tag ships with IRCord and has a fixed meaning. Tags that server owners add only filter."`
	ConversationIDs []string `json:"conversationIds" nullable:"false" doc:"Your joined channels with this tag. Channels you are not in are never listed."`
}

// ChannelTagCounts returns, for each tag on the server's list, how many
// stored channels carry it, across every network and account. Server owners
// see the counts before they remove a tag.
func (m *Manager) ChannelTagCounts() (map[string]int, error) {
	m.sharedMu.Lock()
	defer m.sharedMu.Unlock()
	if err := m.loadSharedChannels(); err != nil {
		return nil, ErrStorage
	}
	counts := map[string]int{}
	for _, v := range m.shared {
		for _, id := range channeltag.Normalize(v.Tags) {
			counts[id]++
		}
	}
	return counts, nil
}

// ChannelTags returns the server's tag list and, for each tag, the account's
// joined channels that carry it.
func (m *Manager) ChannelTags(owner string) ([]ChannelTagUse, error) {
	list := channeltag.List()
	out := make([]ChannelTagUse, 0, len(list))
	w := m.space(owner)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.deleted {
		return nil, ErrNotFound
	}
	for _, tag := range list {
		use := ChannelTagUse{ID: tag.ID, Name: tag.Name, BuiltIn: tag.BuiltIn, ConversationIDs: []string{}}
		for id, conv := range w.conversations {
			if slices.Contains(joinedChannelTags(conv), tag.ID) && m.partyAccess(owner, id) == nil {
				use.ConversationIDs = append(use.ConversationIDs, id)
			}
		}
		slices.Sort(use.ConversationIDs)
		out = append(out, use)
	}
	return out, nil
}
