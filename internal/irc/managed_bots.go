package irc

import (
	"strings"

	"github.com/lrstanley/girc"
)

// SetManagedBot records whether owner is a bot that another account manages. A managed bot is
// never marked away for having no IRCord client, and marks itself as a bot on the home network.
func (m *Manager) SetManagedBot(owner string, managed bool) {
	m.managedMu.Lock()
	if m.managedBots == nil {
		m.managedBots = map[string]bool{}
	}
	if managed {
		m.managedBots[owner] = true
	} else {
		delete(m.managedBots, owner)
	}
	m.managedMu.Unlock()
	if !managed {
		return
	}
	// An automatic away that was already sent is taken back.
	m.SetAutoAway(owner, false)
	w := m.space(owner)
	w.mu.Lock()
	c := w.connections[m.options.Home.ID]
	w.mu.Unlock()
	if c != nil {
		c.markManagedBot()
	}
}

// managedBot reports whether owner is a managed bot. It reads memory only.
func (m *Manager) managedBot(owner string) bool {
	m.managedMu.RLock()
	defer m.managedMu.RUnlock()
	return m.managedBots[owner]
}

// markManagedBot sets the network's bot mode on a managed bot's own home connection. It does
// nothing on another network, on a network without a bot mode, or for an account that isn't
// a managed bot.
func (c *connection) markManagedBot() {
	if !c.home() || !c.manager.managedBot(c.owner.ownerID) {
		return
	}
	mode := c.botMode()
	if mode == "" {
		return
	}
	c.owner.mu.Lock()
	nick := c.owner.networks[c.config.ID].Nick
	c.owner.mu.Unlock()
	if nick == "" {
		nick = c.currentNick()
	}
	_ = c.enqueue(&girc.Event{Command: "MODE", Params: []string{nick, "+" + mode}})
}

// MemberForAccount returns the member that stands for an account on owner's connection to
// network: a known member logged in to that account, else the member for the nickname equal
// to the account name, created when the workspace hasn't met it yet. It reports false when
// the network has no live connection or the name can't be a nickname.
func (m *Manager) MemberForAccount(owner, network, account string) (Member, bool) {
	c, err := m.connection(owner, network)
	if err != nil || !girc.IsValidNick(account) {
		return Member{}, false
	}
	w := c.owner
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, member := range w.members {
		if strings.HasPrefix(id, network+":") && strings.EqualFold(member.Account, account) {
			return clone(member), true
		}
	}
	return clone(c.member(account, "")), true
}
