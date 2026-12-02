package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ircord/backend/internal/storage"
)

// botCalls records what a bot service reported to its callbacks, in order.
type botCalls struct{ list []string }

func (c *botCalls) add(format string, args ...string) {
	c.list = append(c.list, format+" "+strings.Join(args, " "))
}

func botService(t *testing.T) (*Service, *storage.Store, *fakeErgo, *botCalls) {
	t.Helper()
	store, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fake := &fakeErgo{accounts: map[string]string{"ircbot": "irc-bot-password"}, retired: map[string]bool{}}
	calls := &botCalls{}
	s := New(store, Options{Registration: true, Accounts: fake, OnboardingNetworkID: "home",
		Provision: func(owner, username, password string) error {
			calls.add("provision", username)
			return nil
		},
		ProvisionBot: func(owner, username, password string) error {
			calls.add("provision-bot", username)
			return nil
		},
		PasswordChanged: func(owner, password string) error {
			calls.add("password-changed", owner)
			return nil
		},
		SignedOut: func(owner string) error {
			calls.add("signed-out", owner)
			return nil
		},
		BotOrphaned: func(bot string) { calls.add("orphaned", bot) },
	})
	t.Cleanup(s.Close)
	return s, store, fake, calls
}

func principalOf(t *testing.T, s *Service, username, password string, signup bool) Principal {
	t.Helper()
	p, err := s.Authenticate(signIn(t, s, username, password, signup))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClaimBotNeedsTheBotsPassword(t *testing.T) {
	s, _, _, _ := botService(t)
	robo := principalOf(t, s, "robo", "robo-password", true)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	ctx := context.Background()

	account, created, err := s.ClaimBot(ctx, alice, BotLink{Username: "robo", Password: "robo-password"}, false)
	if err != nil || created || account.ID != robo.Account.ID {
		t.Fatal("the right password didn't return the account", account, created, err)
	}
	if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: "ROBO", Password: "wrong-password"}, false); !errors.Is(err, ErrBotProof) {
		t.Fatal("a wrong password was accepted", err)
	}
	var invalid InvalidError
	if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: " Alice ", Password: "correct-horse"}, false); !errors.As(err, &invalid) {
		t.Fatal("the account's own name was accepted", err)
	}
	// Three tries are used, the one with the account's own name included. The eleventh try
	// inside the window is limited, right or wrong.
	for i := 0; i < passwordAttempts-3; i++ {
		if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: "robo", Password: "wrong-password"}, false); !errors.Is(err, ErrBotProof) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: "robo", Password: "robo-password"}, false); !errors.Is(err, ErrLimited) {
		t.Fatal("the eleventh try wasn't limited", err)
	}
}

func TestClaimBotCreatesOnlyWhenAllowed(t *testing.T) {
	s, store, fake, calls := botService(t)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	ctx := context.Background()
	calls.list = nil

	if _, _, err := s.ClaimBot(ctx, alice, BotLink{Username: "newbot", Password: "newbot-password"}, false); !errors.Is(err, ErrBotCreation) {
		t.Fatal("an account was created without permission", err)
	}
	if _, _, err := store.AccountByUsername("newbot"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("a refused claim left an account", err)
	}
	if _, ok := fake.accounts["newbot"]; ok {
		t.Fatal("a refused claim registered on the IRC server")
	}

	account, created, err := s.ClaimBot(ctx, alice, BotLink{Username: "newbot", Password: "newbot-password"}, true)
	if err != nil || !created || account.Username != "newbot" {
		t.Fatal("the account wasn't created", account, created, err)
	}
	if account.OnboardingNetworkID != "" {
		t.Fatal("a bot gets profile setup", account.OnboardingNetworkID)
	}
	if !slices.Equal(calls.list, []string{"provision-bot newbot"}) {
		t.Fatal("the bot was provisioned wrongly", calls.list)
	}
	if fake.accounts["newbot"] != "newbot-password" {
		t.Fatal("the bot has no account on the IRC server")
	}

	// A name the IRC server has with another password is refused; with the same password it
	// becomes an account here. This is a bot that already runs on the server.
	if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: "ircbot", Password: "another-password"}, true); !errors.Is(err, ErrUsernameTaken) {
		t.Fatal("a name on the IRC server was taken over", err)
	}
	if _, _, err = store.AccountByUsername("ircbot"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("a refused claim left an account", err)
	}
	if fake.accounts["ircbot"] != "irc-bot-password" {
		t.Fatal("the IRC server's password changed")
	}
	account, created, err = s.ClaimBot(ctx, alice, BotLink{Username: "ircbot", Password: "irc-bot-password"}, true)
	if err != nil || !created || account.Username != "ircbot" {
		t.Fatal("an existing IRC account wasn't added", account, created, err)
	}
	var invalid InvalidError
	if _, _, err = s.ClaimBot(ctx, alice, BotLink{Username: "x y", Password: "newbot-password"}, true); !errors.As(err, &invalid) {
		t.Fatal("an invalid name was accepted", err)
	}
}

func ownerLog(t *testing.T, store *storage.Store) []storage.OwnerEvent {
	t.Helper()
	events, err := store.OwnerEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(events)
	return events
}

func TestBotOwnerSetsTheBotsPassword(t *testing.T) {
	s, store, fake, calls := botService(t)
	robo := principalOf(t, s, "robo", "robo-password", true)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	if _, err := store.LinkBotOwner(robo.Account.ID, alice.Account.ID, storage.BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := store.AddPasskey(storage.StoredPasskey{ID: "key", Owner: robo.Account.ID, Name: "Key", CredentialID: []byte("cred"), Credential: []byte("{}")}, robo.Session.ID, 20); err != nil {
		t.Fatal(err)
	}
	bot, err := store.Bot(context.Background(), robo.Account.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := store.PasswordHash(robo.Account.ID)
	calls.list = nil

	if _, err = s.SetBotPassword(context.Background(), alice, bot, BotPasswordChange{Current: "not-my-password", Password: "bots-new-password"}); !errors.Is(err, ErrWrongPassword) {
		t.Fatal("a wrong own password was accepted", err)
	}
	if after, _ := store.PasswordHash(robo.Account.ID); after != before || fake.accounts["robo"] != "robo-password" {
		t.Fatal("a refused change altered the bot")
	}

	result, err := s.SetBotPassword(context.Background(), alice, bot, BotPasswordChange{Current: "correct-horse", Password: "bots-new-password"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ResetCompleted || result.SessionsRevoked != 1 || result.PasskeysRemoved != 1 || result.Username != "robo" {
		t.Fatalf("result = %+v", result)
	}
	if fake.accounts["robo"] != "bots-new-password" {
		t.Fatal("the IRC account has the old password")
	}
	if !errors.Is(login(s, "robo", "robo-password"), ErrUnauthorized) || login(s, "robo", "bots-new-password") != nil {
		t.Fatal("the bot's password didn't change")
	}
	if s.SessionActive(robo) {
		t.Fatal("a session of the bot survived")
	}
	if keys, _ := store.Passkeys(robo.Account.ID); len(keys) != 0 {
		t.Fatal("the bot kept a passkey", keys)
	}
	if !slices.Contains(calls.list, "password-changed "+robo.Account.ID) {
		t.Fatal("the saved IRC login wasn't updated", calls.list)
	}
	if !s.SessionActive(alice) {
		t.Fatal("the owner was signed out")
	}
	// The owner's name is on the change, and the operator log stays empty.
	var rows []string
	for _, e := range ownerLog(t, store) {
		rows = append(rows, e.Actor+" "+e.Action+" "+e.Target+" "+e.Outcome)
		if strings.Contains(e.Reason+e.Outcome, "password") {
			t.Fatal("credential text in the log", e)
		}
	}
	if !slices.Equal(rows, []string{"alice bot-password robo completed"}) {
		t.Fatal("owner log", rows)
	}
	if got := auditLog(t, store); len(got) != 0 {
		t.Fatal("an owner's change went to the operator log", got)
	}
	var invalid InvalidError
	if _, err = s.SetBotPassword(context.Background(), alice, bot, BotPasswordChange{Current: "correct-horse", Password: "short"}); !errors.As(err, &invalid) {
		t.Fatal("a weak password was accepted", err)
	}
}

func TestOperatorResetStillAuditsAsOperator(t *testing.T) {
	s, store, _, _ := botService(t)
	signIn(t, s, "alice", "correct-horse", true)
	if _, err := s.ResetPassword(context.Background(), "alice", PasswordReset{Password: "operator-chosen"}); err != nil {
		t.Fatal(err)
	}
	if got := auditLog(t, store); len(got) != 1 || got[0] != "password-reset alice completed" {
		t.Fatal("operator log", got)
	}
	if rows := ownerLog(t, store); len(rows) != 0 {
		t.Fatal("an operator reset went to the owner log", rows)
	}
}

func TestDeletingTheOwnerReleasesTheBot(t *testing.T) {
	s, store, _, calls := botService(t)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	plain := principalOf(t, s, "plain", "correct-horse", true)
	account, _, err := s.ClaimBot(context.Background(), alice, BotLink{Username: "newbot", Password: "newbot-password"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.LinkBotOwner(account.ID, alice.Account.ID, storage.BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}

	calls.list = nil
	if err = s.Delete(plain.Account.ID); err != nil {
		t.Fatal(err)
	}
	for _, call := range calls.list {
		if strings.HasPrefix(call, "orphaned "+account.ID) || strings.HasPrefix(call, "signed-out "+account.ID) {
			t.Fatal("deleting an account that owns nothing released a bot", calls.list)
		}
	}

	calls.list = nil
	if err = s.Delete(alice.Account.ID); err != nil {
		t.Fatal(err)
	}
	orphaned := slices.Index(calls.list, "orphaned "+account.ID)
	signedOut := slices.Index(calls.list, "signed-out "+account.ID)
	if orphaned < 0 || signedOut < orphaned {
		t.Fatal("the bot wasn't released in order", calls.list)
	}
	if ok, _ := store.IsManagedBot(account.ID); ok {
		t.Fatal("the bot is still managed")
	}
	if _, _, err = store.AccountByUsername("newbot"); err != nil {
		t.Fatal("the bot account went with its owner", err)
	}
}

// A managed bot that signs out of its last device stays on IRC; once it is released it goes
// offline like any account.
func TestManagedBotStaysOnIRCWhenItSignsOut(t *testing.T) {
	s, store, _, calls := botService(t)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	robo := principalOf(t, s, "robo", "robo-password", true)
	if _, err := store.LinkBotOwner(robo.Account.ID, alice.Account.ID, storage.BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	calls.list = nil
	if err := s.Logout(httptest.NewRecorder(), robo); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(calls.list, "signed-out "+robo.Account.ID) {
		t.Fatal("a managed bot was taken off IRC when it signed out", calls.list)
	}
	if _, err := store.UnlinkBot(robo.Account.ID); err != nil {
		t.Fatal(err)
	}
	again := principalOf(t, s, "robo", "robo-password", false)
	calls.list = nil
	if err := s.Logout(httptest.NewRecorder(), again); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls.list, "signed-out "+robo.Account.ID) {
		t.Fatal("a released bot stayed on IRC after it signed out", calls.list)
	}
}

// Whichever way a managed bot's account goes, its in-memory flag goes with it.
func TestDeletingAManagedBotClearsItsFlag(t *testing.T) {
	s, store, _, calls := botService(t)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	robo := principalOf(t, s, "robo", "robo-password", true)
	if _, err := store.LinkBotOwner(robo.Account.ID, alice.Account.ID, storage.BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	calls.list = nil
	if err := s.Delete(robo.Account.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls.list, "orphaned "+robo.Account.ID) {
		t.Fatal("the deleted bot's flag stayed", calls.list)
	}
}

func TestPruneKeepsManagedBots(t *testing.T) {
	s, store, _, _ := botService(t)
	alice := principalOf(t, s, "alice", "correct-horse", true)
	bot, err := store.CreateUser("robo-id", "robo", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.CreateUser("plain-id", "plain", "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.LinkBotOwner(bot.ID, alice.Account.ID, storage.BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-100 * 24 * time.Hour).UnixNano()
	if _, err = store.DB.Exec("UPDATE accounts SET last_seen_ns=? WHERE id IN ('robo-id','plain-id')", old); err != nil {
		t.Fatal(err)
	}
	if err = s.PruneExpired(); err != nil {
		t.Fatal(err)
	}
	if exists, _ := store.AccountExistsByID("robo-id"); !exists {
		t.Fatal("a managed bot was pruned")
	}
	if exists, _ := store.AccountExistsByID("plain-id"); exists {
		t.Fatal("a plain account wasn't pruned")
	}
}

// A confirmation a desktop app collected for one bot action works for that action only.
func TestBotConfirmationsAreBoundToTheirAction(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	app := signedUp(t, s, "alice")
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	key := newTestDevice(app.Account.ID)
	addTestPasskey(t, s, app, key, "correct-horse")
	unlimit := func() {
		s.mu.Lock()
		delete(s.attempts, "ceremony "+app.Account.ID)
		s.mu.Unlock()
	}
	actions := []string{ConfirmActionBotPassword, ConfirmActionBotHandover, ConfirmActionBotDelete}
	for _, action := range actions {
		for _, other := range append([]string{ConfirmActionPassword, ConfirmActionDeleteAccount}, actions...) {
			if other == action {
				continue
			}
			unlimit()
			c := collectedConfirmation(t, s, app, browser, key, action)
			if err := s.Prove(app, "", c.Confirmation, other); !errors.Is(err, ErrConfirmationAction) {
				t.Fatalf("a %s confirmation was accepted for %s: %v", action, other, err)
			}
		}
		unlimit()
		c := collectedConfirmation(t, s, app, browser, key, action)
		if err := s.Prove(app, "", c.Confirmation, action); err != nil {
			t.Fatalf("a %s confirmation was refused for its own action: %v", action, err)
		}
		if err := s.Prove(app, "", c.Confirmation, action); !errors.Is(err, ErrConfirmation) {
			t.Fatalf("a %s confirmation was used twice: %v", action, err)
		}
	}
	// A confirmation made in the browser itself works for every action.
	unlimit()
	if err := s.Prove(browser, "", confirmWith(t, s, browser, key), ConfirmActionBotDelete); err != nil {
		t.Fatalf("a passkey confirmation was refused: %v", err)
	}
	var invalid InvalidError
	if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: "bot-owner"}); !errors.As(err, &invalid) {
		t.Fatal("an unknown action started a hand-off", err)
	}
}
