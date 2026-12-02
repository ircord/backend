package irc

import (
	"strings"
	"testing"
)

// homeBotFixture is botFixture whose network is the home network.
func homeBotFixture(t *testing.T, isupport map[string]string) *connection {
	t.Helper()
	c := botFixture(t, isupport)
	c.manager.options.Home = NetworkConfig{ID: "net", Host: c.config.Host, Port: c.config.Port}
	c.owner.mu.Lock()
	n := c.owner.networks["net"]
	n.Nick = "Me"
	c.owner.networks["net"] = n
	c.owner.mu.Unlock()
	return c
}

// queued drains what the connection has queued to send, as lines.
func queued(c *connection) []string {
	var lines []string
	for {
		select {
		case batch := <-c.queue:
			for _, e := range batch {
				lines = append(lines, e.Command+" "+strings.Join(e.Params, " "))
			}
		default:
			return lines
		}
	}
}

func TestManagedBotMarksItselfOnTheHomeNetwork(t *testing.T) {
	c := homeBotFixture(t, map[string]string{"BOT": "B"})
	c.markManagedBot()
	if got := queued(c); len(got) != 0 {
		t.Fatal("an account that isn't a managed bot marked itself", got)
	}
	c.manager.managedMu.Lock()
	c.manager.managedBots = map[string]bool{"alice": true}
	c.manager.managedMu.Unlock()
	c.markManagedBot()
	if got := queued(c); len(got) != 1 || got[0] != "MODE Me +B" {
		t.Fatal("the managed bot didn't set the bot mode", got)
	}

	// The letter is the network's own.
	c.owner.mu.Lock()
	c.owner.networks["net"] = Network{ID: "net", Nick: "Me", ISupport: map[string]string{"BOT": "b"}}
	c.owner.mu.Unlock()
	c.markManagedBot()
	if got := queued(c); len(got) != 1 || got[0] != "MODE Me +b" {
		t.Fatal("the managed bot used another letter", got)
	}

	// A network without a bot mode gets nothing.
	c.owner.mu.Lock()
	c.owner.networks["net"] = Network{ID: "net", Nick: "Me", ISupport: map[string]string{}}
	c.owner.mu.Unlock()
	c.markManagedBot()
	if got := queued(c); len(got) != 0 {
		t.Fatal("a network without a bot mode was sent one", got)
	}

	// A network that isn't the home network gets nothing.
	other := homeBotFixture(t, map[string]string{"BOT": "B"})
	other.manager.options.Home = NetworkConfig{ID: "elsewhere", Host: "irc.example.test", Port: 6697}
	other.manager.SetManagedBot("alice", true)
	other.markManagedBot()
	if got := queued(other); len(got) != 0 {
		t.Fatal("a managed bot marked itself on a network that isn't the home network", got)
	}
}

func TestSettingTheManagedFlagMarksAConnectedBot(t *testing.T) {
	c := homeBotFixture(t, map[string]string{"BOT": "B"})
	c.manager.SetManagedBot("alice", true)
	if got := queued(c); len(got) != 1 || got[0] != "MODE Me +B" {
		t.Fatal("a connected bot wasn't marked when it became managed", got)
	}
	c.manager.SetManagedBot("alice", false)
	c.markManagedBot()
	if got := queued(c); len(got) != 0 {
		t.Fatal("a released bot is still marked", got)
	}
}

func TestManagedBotIsNeverAutoAway(t *testing.T) {
	c := homeBotFixture(t, map[string]string{"BOT": "B"})
	m := c.manager
	w := c.owner
	w.mu.Lock()
	w.policy.Settings.AutoAwayDelay = 45
	w.mu.Unlock()
	if got := m.AutoAwayDelay("alice"); got.Seconds() != 45 {
		t.Fatal("the delay of a normal account changed", got)
	}
	m.SetAutoAway("alice", true)
	if got := queued(c); len(got) != 1 || got[0] != "AWAY Away (no active IRCord client)" {
		t.Fatal("a normal account wasn't marked away", got)
	}

	// Becoming a managed bot takes back an automatic away that was already sent.
	m.SetManagedBot("alice", true)
	if got := queued(c); len(got) != 2 || got[0] != "AWAY " || got[1] != "MODE Me +B" {
		t.Fatal("the away wasn't taken back", got)
	}
	if got := m.AutoAwayDelay("alice"); got != 0 {
		t.Fatal("a managed bot has an away delay", got)
	}
	m.SetAutoAway("alice", true)
	if got := queued(c); len(got) != 0 {
		t.Fatal("a managed bot was marked away", got)
	}
}

func TestMemberForAccount(t *testing.T) {
	c := homeBotFixture(t, map[string]string{"BOT": "B"})
	m := c.manager
	w := c.owner
	w.mu.Lock()
	w.members["net:pp"] = Member{ID: "net:pp", Nick: "pp", Account: "peter", DisplayName: "Peter"}
	w.members["other:x"] = Member{ID: "other:x", Nick: "x", Account: "stranger"}
	c.nicks["pp"] = "net:pp"
	w.mu.Unlock()

	got, ok := m.MemberForAccount("alice", "net", "PETER")
	if !ok || got.ID != "net:pp" || got.DisplayName != "Peter" {
		t.Fatal("a member seen under another nickname wasn't found", got, ok)
	}
	// A member of another network never stands in.
	first, ok := m.MemberForAccount("alice", "net", "stranger")
	if !ok || first.ID == "other:x" || first.Nick != "stranger" || !strings.HasPrefix(first.ID, "net:") {
		t.Fatal("an unknown account wasn't created on this network", first, ok)
	}
	if again, _ := m.MemberForAccount("alice", "net", "stranger"); again.ID != first.ID {
		t.Fatal("the same account got two members", first.ID, again.ID)
	}
	// The viewer's own nickname is the viewer's own member.
	w.mu.Lock()
	self := w.networkSelf("net")
	w.mu.Unlock()
	if own, ok := m.MemberForAccount("alice", "net", "Me"); !ok || own.ID != self.ID {
		t.Fatal("the viewer's own account wasn't the viewer's member", own, self.ID)
	}
	for _, name := range []string{"", "bad name", "#channel"} {
		if _, ok := m.MemberForAccount("alice", "net", name); ok {
			t.Fatalf("%q can't be a nickname", name)
		}
	}
	if _, ok := m.MemberForAccount("alice", "missing", "peter"); ok {
		t.Fatal("a network without a connection returned a member")
	}
	if _, ok := m.MemberForAccount("nobody", "net", "peter"); ok {
		t.Fatal("an account without a workspace returned a member")
	}
}
