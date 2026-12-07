package irc

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"ircord/backend/internal/channeltag"
	"ircord/backend/internal/model"
)

// ErrNotChannelOperator rejects a channel-wide settings change from a member
// without operator (or higher) status in that channel.
var ErrNotChannelOperator = errors.New("changing channel settings needs channel operator status")

type ChannelSettings = model.ChannelSettings

// ChannelSettingsInput is a partial update; nil fields keep their value.
type ChannelSettingsInput struct {
	Notifications *string
	GroupMentions *string
	NSFW          *bool
	// Tags replaces the channel's tags; an empty list removes them all.
	Tags        *[]string
	ServerViews *string
}

func defaultChannelSettings() ChannelSettings {
	return ChannelSettings{Notifications: "default", GroupMentions: "ops", Tags: []string{}, ServerViews: "auto"}
}

// hiddenModes keep a channel out of server-wide views unless its operators
// choose include: secret, private, invite-only and key. The channel guide
// hides secret, invite-only and keyed channels by the same reasoning.
const hiddenModes = "spik"

// inServerViews is the participation rule of server-wide views for one of the
// account's conversations. It reads only what the account's own connection
// verified: the joined state, the shared settings applied at the join, and the
// mode list received since the join. Unknown modes count as hidden.
func inServerViews(conv Conversation) bool {
	if conv.Kind != "channel" || conv.Party != nil || !conv.Joined || conv.Kicked != nil || conv.ChannelSettings == nil {
		return false
	}
	switch conv.ChannelSettings.ServerViews {
	case "include":
		return true
	case "exclude":
		return false
	}
	return conv.ModesKnown && conv.HiddenModes == ""
}

// sharedNetworkKey identifies the upstream network independently of the
// account-local network ID: the lower-cased host:port (as per-network
// passwords are keyed) plus the server's ISUPPORT NETWORK name, so two
// upstream networks behind one host:port do not share settings. A non-empty
// scope (the account ID) limits the key to one account; see bouncerRoute.
func sharedNetworkKey(cfg NetworkConfig, networkName, scope string) string {
	key := net.JoinHostPort(strings.ToLower(cfg.Host), strconv.Itoa(cfg.Port)) + "/" + strings.ToLower(networkName)
	if scope != "" {
		key += "/account:" + scope
	}
	return key
}

// bouncerRoute reports a connection through a bouncer (soju, ZNC), which
// serves several upstream networks on one host:port and picks one from the
// login (user/network). Its NETWORK name comes from whichever upstream the
// login reaches, so it cannot identify a network shared between accounts;
// such channels keep their settings to the one account.
func bouncerRoute(cfg NetworkConfig, caps map[string]bool, support map[string]string) bool {
	logins := []string{cfg.Username, cfg.SASLUser, cfg.ServerPassword}
	if cfg.Auth != nil {
		logins = append(logins, cfg.Auth.Account)
	}
	for _, v := range logins {
		if strings.Contains(v, "/") {
			return true
		}
	}
	for name := range caps {
		if name == "soju.im/bouncer-networks" || strings.HasPrefix(name, "znc.in/") {
			return true
		}
	}
	_, netID := support["BOUNCER_NETID"]
	return netID
}

// sharedChannelKey is the store key for a channel on c's upstream network.
// Callers hold w.mu; it takes c.mu briefly.
func (c *connection) sharedChannelKey(conv Conversation) (network, channel string) {
	w := c.owner
	support := w.networks[c.config.ID].ISupport
	c.mu.Lock()
	bouncer := bouncerRoute(c.config, c.caps, support)
	c.mu.Unlock()
	scope := ""
	if bouncer {
		scope = w.ownerID
	}
	return sharedNetworkKey(c.config, support["NETWORK"], scope), c.fold(c.target(conv))
}

// loadSharedChannels reads the stored settings once. A failed read is not
// remembered, so the next call retries. Callers hold sharedMu.
func (m *Manager) loadSharedChannels() error {
	if m.sharedLoaded {
		return nil
	}
	shared := map[string]ChannelSettings{}
	if m.options.Store != nil {
		rows, err := m.options.Store.SharedChannels()
		if err != nil {
			slog.Error("Loading channel settings failed; will retry", "error", err)
			return err
		}
		for _, row := range rows {
			v := defaultChannelSettings()
			if json.Unmarshal(row.Payload, &v) == nil {
				shared[row.Network+"\x00"+row.Channel] = normalChannelSettings(v)
			}
		}
	}
	m.shared, m.sharedLoaded = shared, true
	return nil
}

func normalChannelSettings(v ChannelSettings) ChannelSettings {
	switch v.Notifications {
	case "default", "all", "mentions", "none":
	default:
		v.Notifications = "default"
	}
	switch v.GroupMentions {
	case "all", "ops", "off":
	default:
		v.GroupMentions = "ops"
	}
	switch v.ServerViews {
	case "auto", "include", "exclude":
	default:
		v.ServerViews = "auto"
	}
	v.Tags = channeltag.Normalize(v.Tags)
	return v
}

// sharedChannel returns the stored settings or the defaults; ok is false when
// the settings cannot be read right now. Lock order: workspace mutex before
// sharedMu.
func (m *Manager) sharedChannel(network, channel string) (ChannelSettings, bool) {
	m.sharedMu.Lock()
	defer m.sharedMu.Unlock()
	if m.loadSharedChannels() != nil {
		return ChannelSettings{}, false
	}
	if v, ok := m.shared[network+"\x00"+channel]; ok {
		// A tag that left the list is never returned, even before a prune
		// has rewritten the stored row.
		v.Tags = channeltag.Normalize(v.Tags)
		return v, true
	}
	return defaultChannelSettings(), true
}

// applyChannelSettings makes a joined channel carry the shared settings.
// When the settings cannot be
// read, the conversation keeps what it has rather than falling back to
// defaults. Callers hold w.mu.
func (c *connection) applyChannelSettings(conv *Conversation) {
	defer func() { conv.InServerViews = inServerViews(*conv) }()
	if conv.Party != nil {
		return
	}
	if conv.Kind != "channel" {
		return
	}
	network, channel := c.sharedChannelKey(*conv)
	conv.ChannelIdentity = &model.ChannelIdentity{Network: network, Channel: channel}
	value, ok := c.manager.sharedChannel(network, channel)
	if !ok {
		return
	}
	conv.ChannelSettings = &value
}

// clearChannelSettings removes channel policy from a channel this account is
// no longer in, so a non-member never sees values that look current. Such a
// channel takes no part in server-wide views.
func clearChannelSettings(conv *Conversation) {
	if conv.Kind == "channel" {
		conv.ChannelSettings = nil
		conv.InServerViews = false
	}
}

// SetChannelSettings changes a channel's shared settings. The caller must be
// joined and hold operator status or higher there right now; every joined
// IRCord member of the same upstream channel receives the new values.
func (m *Manager) SetChannelSettings(owner, conversation string, in ChannelSettingsInput) (Conversation, error) {
	if m.options.Store != nil {
		if party, e := m.options.Store.PartyByConversation(conversation); e == nil && party.State != "converted" {
			return Conversation{}, ErrForbidden
		}
	}
	if in.Notifications != nil {
		switch *in.Notifications {
		case "default", "all", "mentions", "none":
		default:
			return Conversation{}, fmt.Errorf("notifications must be default, all, mentions or none")
		}
	}
	if in.GroupMentions != nil {
		switch *in.GroupMentions {
		case "all", "ops", "off":
		default:
			return Conversation{}, fmt.Errorf("group mentions must be all, ops or off")
		}
	}
	if in.ServerViews != nil {
		switch *in.ServerViews {
		case "auto", "include", "exclude":
		default:
			return Conversation{}, fmt.Errorf("server views must be auto, include or exclude")
		}
	}
	if in.Tags != nil {
		if detail := channeltag.Check(*in.Tags); detail != "" {
			return Conversation{}, serviceError(422, detail)
		}
	}
	w := m.space(owner)
	w.mu.Lock()
	conv, ok := w.conversations[conversation]
	if !ok || w.deleted || conv.Kind != "channel" {
		w.mu.Unlock()
		return Conversation{}, ErrNotFound
	}
	c := w.connections[conv.NetworkID]
	if c == nil || !conv.Joined {
		w.mu.Unlock()
		return Conversation{}, ErrNotChannelOperator
	}
	if !channelAt(conv, w.networks[conv.NetworkID].ISupport, w.self.ID, 'o') {
		w.mu.Unlock()
		return Conversation{}, ErrNotChannelOperator
	}
	network, channel := c.sharedChannelKey(conv)
	nick := w.networks[conv.NetworkID].Nick
	w.mu.Unlock()

	m.sharedMu.Lock()
	if err := m.loadSharedChannels(); err != nil {
		m.sharedMu.Unlock()
		return Conversation{}, ErrStorage
	}
	key := network + "\x00" + channel
	value, ok := m.shared[key]
	if !ok {
		value = defaultChannelSettings()
	}
	before := value
	if in.Notifications != nil {
		value.Notifications = *in.Notifications
	}
	if in.GroupMentions != nil {
		value.GroupMentions = *in.GroupMentions
	}
	if in.NSFW != nil {
		value.NSFW = *in.NSFW
	}
	if in.Tags != nil {
		value.Tags = channeltag.Normalize(*in.Tags)
	}
	if in.ServerViews != nil {
		value.ServerViews = *in.ServerViews
	}
	if value.Notifications == before.Notifications && value.GroupMentions == before.GroupMentions && value.NSFW == before.NSFW &&
		slices.Equal(value.Tags, before.Tags) && value.ServerViews == before.ServerViews {
		// Nothing changes: no write, no broadcast, and "last changed by" stays true.
		m.sharedMu.Unlock()
		w.mu.Lock()
		defer w.mu.Unlock()
		if conv, ok = w.conversations[conversation]; !ok || w.deleted {
			return Conversation{}, ErrNotFound
		}
		return clone(conv), nil
	}
	now := time.Now().UTC()
	value.UpdatedAt, value.UpdatedBy = &now, nick
	if m.options.Store != nil {
		raw, _ := json.Marshal(value)
		if err := m.options.Store.SaveSharedChannel(network, channel, raw); err != nil {
			m.sharedMu.Unlock()
			return Conversation{}, ErrStorage
		}
	}
	m.shared[key] = value
	m.sharedMu.Unlock()

	m.publishChannelSettings(network, channel)

	w.mu.Lock()
	defer w.mu.Unlock()
	conv, ok = w.conversations[conversation]
	if !ok || w.deleted {
		return Conversation{}, ErrNotFound
	}
	if w.storageErr != nil {
		return Conversation{}, ErrStorage
	}
	return clone(conv), nil
}

// PruneChannelTags removes tags that are no longer on the server's tag list
// from every stored channel's settings, and sends the changed settings to the
// channels' members. Call it after a tag leaves the list. It reads the stored
// rows rather than the loaded values, so it also catches a row that an earlier,
// interrupted prune left behind. The channel's "last changed by" stays as it
// was, because no channel operator made the change.
func (m *Manager) PruneChannelTags() error {
	if m.options.Store == nil {
		return nil
	}
	m.sharedMu.Lock()
	if err := m.loadSharedChannels(); err != nil {
		m.sharedMu.Unlock()
		return ErrStorage
	}
	rows, err := m.options.Store.SharedChannels()
	if err != nil {
		m.sharedMu.Unlock()
		return ErrStorage
	}
	type channelKey struct{ network, channel string }
	changed := []channelKey{}
	// A failed save stops the prune, but the rows rewritten before it are
	// still sent to their members; a retry skips them as already clean.
	var failed error
	for _, row := range rows {
		var stored struct {
			Tags []string `json:"tags"`
		}
		if json.Unmarshal(row.Payload, &stored) != nil || !slices.ContainsFunc(stored.Tags, func(id string) bool { return !channeltag.Known(id) }) {
			continue
		}
		value := defaultChannelSettings()
		if json.Unmarshal(row.Payload, &value) != nil {
			continue
		}
		value = normalChannelSettings(value)
		raw, _ := json.Marshal(value)
		if err := m.options.Store.SaveSharedChannel(row.Network, row.Channel, raw); err != nil {
			failed = ErrStorage
			break
		}
		m.shared[row.Network+"\x00"+row.Channel] = value
		changed = append(changed, channelKey{row.Network, row.Channel})
	}
	m.sharedMu.Unlock()
	for _, key := range changed {
		m.publishChannelSettings(key.network, key.channel)
	}
	return failed
}

// publishChannelSettings delivers the current shared value to every workspace
// that retains the channel, through that account's own private event stream.
// Former members receive an unchanged conversation to invalidate Links, never
// the current shared settings. Closed conversations receive nothing.
func (m *Manager) publishChannelSettings(network, channel string) {
	m.mu.Lock()
	spaces := make([]*workspace, 0, len(m.owners))
	for _, w := range m.owners {
		spaces = append(spaces, w)
	}
	m.mu.Unlock()
	for _, w := range spaces {
		<-w.loaded
		w.mu.Lock()
		if !w.deleted {
			for id, conv := range w.conversations {
				c := w.connections[conv.NetworkID]
				if conv.Kind != "channel" || conv.Party != nil {
					continue
				}
				identity := conv.ChannelIdentity
				ready := false
				if c != nil {
					c.mu.Lock()
					ready = c.ready
					c.mu.Unlock()
				}
				if conv.Joined && ready {
					n, ch := c.sharedChannelKey(conv)
					identity = &model.ChannelIdentity{Network: n, Channel: ch}
				}
				if identity == nil || identity.Network != network || identity.Channel != channel {
					continue
				}
				before := conv.ChannelSettings
				if conv.Joined && c != nil {
					value, ok := m.sharedChannel(network, channel)
					if !ok {
						continue
					}
					conv.ChannelIdentity, conv.ChannelSettings = identity, &value
					conv.InServerViews = inServerViews(conv)
					if before != nil && equal(*before, value) {
						continue
					}
				} else {
					clearChannelSettings(&conv)
				}
				w.conversations[id] = conv
				w.emit("conversation.updated", conv)
			}
		}
		w.mu.Unlock()
	}
}
