package storage

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func botsStore(t *testing.T, names ...string) *Store {
	t.Helper()
	s := ownersStore(t)
	for _, name := range names {
		if _, err := s.CreateUser(name+"-id", name, "hash"); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// A name in IRCORD_OWNERS never makes a managed bot a server owner, like the two routes that
// grant ownership.
func TestConfiguredOwnersSkipManagedBots(t *testing.T) {
	s := botsStore(t, "alice", "robo", "boss")
	time.Sleep(time.Millisecond)
	if _, err := s.LinkBotOwner("robo-id", "alice-id", BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	unresolved, bots, err := s.ApplyConfiguredOwners([]string{"boss", "robo"})
	if err != nil || len(unresolved) != 0 || !slices.Equal(bots, []string{"robo"}) {
		t.Fatal("unexpected resolution", unresolved, bots, err)
	}
	if owner, _ := s.IsOwner("robo-id"); owner {
		t.Fatal("a managed bot became a server owner")
	}
	if owner, _ := s.IsOwner("boss-id"); !owner {
		t.Fatal("a person named next to the bot didn't become an owner")
	}
}

func TestBotOwnerLinkAndRules(t *testing.T) {
	ctx := context.Background()
	s := botsStore(t, "alice", "bob", "robo", "boss", "chain")
	created, err := s.LinkBotOwner("robo-id", "alice-id", BotOwnerFromPassword, "alice")
	if err != nil || !created {
		t.Fatal("link failed", created, err)
	}
	if created, err = s.LinkBotOwner("robo-id", "alice-id", BotOwnerFromPassword, "alice"); err != nil || created {
		t.Fatal("linking again must change nothing", created, err)
	}
	if _, err = s.LinkBotOwner("robo-id", "bob-id", BotOwnerFromPassword, "bob"); !errors.Is(err, ErrBotHasOwner) {
		t.Fatal("a second account linked a bot that has an owner", err)
	}
	if ok, _ := s.IsBotOwner("robo-id", "alice-id"); !ok {
		t.Fatal("the owner isn't recognised")
	}
	if ok, _ := s.IsBotOwner("robo-id", "bob-id"); ok {
		t.Fatal("a stranger is the owner")
	}
	if ok, _ := s.IsManagedBot("robo-id"); !ok {
		t.Fatal("the bot isn't managed")
	}
	if ok, _ := s.IsManagedBot("alice-id"); ok {
		t.Fatal("the owner is a managed bot")
	}
	bot, err := s.Bot(ctx, "robo-id")
	if err != nil || bot.Username != "robo" || bot.Owner.Username != "alice" || bot.Owner.Source != BotOwnerFromPassword || bot.Owner.GrantedBy != "alice" || bot.Offer != nil {
		t.Fatalf("unexpected bot %+v %v", bot, err)
	}
	if _, err = s.Bot(ctx, "bob-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("an unlinked account is a bot", err)
	}
	if list, _ := s.BotsOf(ctx, "alice-id"); len(list) != 1 || list[0].ID != "robo-id" {
		t.Fatal("the owner's bots are wrong", list)
	}
	if list, _ := s.BotsOf(ctx, "bob-id"); len(list) != 0 {
		t.Fatal("a stranger lists bots", list)
	}
	if list, _ := s.Bots(ctx, 10); len(list) != 1 {
		t.Fatal("the full list is wrong", list)
	}
	if owner, ok, err := s.BotOwnerByUsername(ctx, "ROBO"); err != nil || !ok || owner.Username != "alice" {
		t.Fatal("owner by username", owner, ok, err)
	}
	if _, ok, _ := s.BotOwnerByUsername(ctx, "bob"); ok {
		t.Fatal("an unlinked account has an owner")
	}
	if ids, _ := s.ManagedBotIDs(); !slices.Equal(ids, []string{"robo-id"}) {
		t.Fatal("managed bot IDs", ids)
	}

	// Each rule refuses with its own error.
	if err = s.GrantOwner("boss-id", OwnerFromOwner, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkBotOwner("boss-id", "bob-id", BotOwnerFromPassword, "bob"); !errors.Is(err, ErrBotIsServerOwner) {
		t.Fatal("a server owner became a bot", err)
	}
	if _, err = s.LinkBotOwner("alice-id", "bob-id", BotOwnerFromPassword, "bob"); !errors.Is(err, ErrBotManagesBots) {
		t.Fatal("an account that manages bots became a bot", err)
	}
	if _, err = s.LinkBotOwner("chain-id", "robo-id", BotOwnerFromPassword, "robo"); !errors.Is(err, ErrOwnerIsBot) {
		t.Fatal("a bot became an owner", err)
	}
	if _, err = s.LinkBotOwner("missing-id", "bob-id", BotOwnerFromPassword, "bob"); !errors.Is(err, ErrNotFound) {
		t.Fatal("a missing account was linked", err)
	}
	for i := 0; i < MaxBotsPerOwner-1; i++ {
		id := "extra-" + string(rune('a'+i))
		if _, err = s.CreateUser(id, id, "hash"); err != nil {
			t.Fatal(err)
		}
		if _, err = s.LinkBotOwner(id, "alice-id", BotOwnerFromPassword, "alice"); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err = s.CreateUser("late-id", "late", "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkBotOwner("late-id", "alice-id", BotOwnerFromPassword, "alice"); !errors.Is(err, ErrBotLimit) {
		t.Fatal("the twenty-first bot was linked", err)
	}

	// After the owner lets go, another account can link the bot.
	if removed, err := s.UnlinkBot("robo-id"); err != nil || !removed {
		t.Fatal("unlink", removed, err)
	}
	if removed, _ := s.UnlinkBot("robo-id"); removed {
		t.Fatal("unlinking twice reports a change")
	}
	if created, err = s.LinkBotOwner("robo-id", "bob-id", BotOwnerFromPassword, "bob"); err != nil || !created {
		t.Fatal("relink after unlink", created, err)
	}
}

func TestBotHandover(t *testing.T) {
	ctx := context.Background()
	s := botsStore(t, "alice", "bob", "carol", "robo", "other")
	if _, err := s.LinkBotOwner("robo-id", "alice-id", BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkBotOwner("other-id", "carol-id", BotOwnerFromPassword, "carol"); err != nil {
		t.Fatal(err)
	}
	if err := s.OfferBot("robo-id", "bob-id", "carol-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("a non-owner made an offer", err)
	}
	if err := s.OfferBot("robo-id", "alice-id", "other-id"); !errors.Is(err, ErrOwnerIsBot) {
		t.Fatal("an offer to a managed bot", err)
	}
	if err := s.OfferBot("robo-id", "alice-id", "missing-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("an offer to nobody", err)
	}
	if err := s.OfferBot("robo-id", "alice-id", "bob-id"); err != nil {
		t.Fatal(err)
	}
	bot, err := s.Bot(ctx, "robo-id")
	if err != nil || bot.Offer == nil || bot.Offer.ID != "bob-id" || bot.Offer.Username != "bob" || !bot.Offer.ExpiresAt.After(bot.Offer.OfferedAt) {
		t.Fatalf("the offer isn't shown %+v %v", bot, err)
	}
	if list, _ := s.BotOffersFor(ctx, "bob-id"); len(list) != 1 || list[0].ID != "robo-id" {
		t.Fatal("the offer isn't listed for the account", list)
	}
	if list, _ := s.BotOffersFor(ctx, "carol-id"); len(list) != 0 {
		t.Fatal("another account sees the offer", list)
	}
	// A second offer replaces the first.
	if err = s.OfferBot("robo-id", "alice-id", "carol-id"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.BotOffersFor(ctx, "bob-id"); len(list) != 0 {
		t.Fatal("the replaced offer is still listed", list)
	}
	if err = s.OfferBot("robo-id", "alice-id", "bob-id"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptBotOffer("robo-id", "carol-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("another account accepted the offer", err)
	}
	former, err := s.AcceptBotOffer("robo-id", "bob-id")
	if err != nil || former != "alice" {
		t.Fatal("accept", former, err)
	}
	bot, _ = s.Bot(ctx, "robo-id")
	if bot.Owner.ID != "bob-id" || bot.Owner.Source != BotOwnerFromHandover || bot.Owner.GrantedBy != "alice" || bot.Offer != nil {
		t.Fatalf("unexpected bot after accept %+v", bot)
	}
	if ok, _ := s.IsBotOwner("robo-id", "alice-id"); ok {
		t.Fatal("the former owner still manages the bot")
	}

	// An old offer can't be accepted and isn't listed.
	if err = s.OfferBot("robo-id", "bob-id", "alice-id"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-BotOfferLifetime - time.Minute).UnixNano()
	if _, err = s.DB.Exec("UPDATE bot_owners SET offered_ns=? WHERE bot_id='robo-id'", old); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptBotOffer("robo-id", "alice-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("an expired offer was accepted", err)
	}
	if list, _ := s.BotOffersFor(ctx, "alice-id"); len(list) != 0 {
		t.Fatal("an expired offer is listed", list)
	}
	if bot, _ = s.Bot(ctx, "robo-id"); bot.Offer != nil {
		t.Fatal("an expired offer is shown", bot.Offer)
	}

	// Cancel and decline clear a valid offer.
	if err = s.OfferBot("robo-id", "bob-id", "alice-id"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.CancelBotOffer("robo-id", "bob-id"); err != nil || !ok {
		t.Fatal("cancel", ok, err)
	}
	if ok, _ := s.CancelBotOffer("robo-id", "bob-id"); ok {
		t.Fatal("cancelling twice reports a change")
	}
	if err = s.OfferBot("robo-id", "bob-id", "alice-id"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.DeclineBotOffer("robo-id", "carol-id"); ok {
		t.Fatal("another account declined the offer")
	}
	if ok, err := s.DeclineBotOffer("robo-id", "alice-id"); err != nil || !ok {
		t.Fatal("decline", ok, err)
	}
	if bot, _ = s.Bot(ctx, "robo-id"); bot.Offer != nil || bot.Owner.ID != "bob-id" {
		t.Fatalf("decline changed the bot %+v", bot)
	}

	// Accepting at the limit is refused.
	for i := 0; i < MaxBotsPerOwner; i++ {
		id := "full-" + string(rune('a'+i))
		if _, err = s.CreateUser(id, id, "hash"); err != nil {
			t.Fatal(err)
		}
		if _, err = s.LinkBotOwner(id, "alice-id", BotOwnerFromPassword, "alice"); err != nil {
			t.Fatal(i, err)
		}
	}
	if err = s.OfferBot("robo-id", "bob-id", "alice-id"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptBotOffer("robo-id", "alice-id"); !errors.Is(err, ErrBotLimit) {
		t.Fatal("accepted past the limit", err)
	}
}

func TestBotOwnerAssignedByAServerOwner(t *testing.T) {
	ctx := context.Background()
	s := botsStore(t, "alice", "bob", "carol", "robo", "boss", "chain")
	former, err := s.AssignBotOwner("robo-id", "alice-id", "boss")
	if err != nil || former != "" {
		t.Fatal("assign", former, err)
	}
	bot, _ := s.Bot(ctx, "robo-id")
	if bot.Owner.ID != "alice-id" || bot.Owner.Source != BotOwnerFromAdmin || bot.Owner.GrantedBy != "boss" {
		t.Fatalf("unexpected bot %+v", bot)
	}
	// The same owner again changes nothing.
	if former, err = s.AssignBotOwner("robo-id", "alice-id", "boss"); err != nil || former != "" {
		t.Fatal("assign again", former, err)
	}
	// A pending offer is gone when the owner changes.
	if err = s.OfferBot("robo-id", "alice-id", "carol-id"); err != nil {
		t.Fatal(err)
	}
	if former, err = s.AssignBotOwner("robo-id", "bob-id", "boss"); err != nil || former != "alice" {
		t.Fatal("change owner", former, err)
	}
	bot, _ = s.Bot(ctx, "robo-id")
	if bot.Owner.ID != "bob-id" || bot.Offer != nil {
		t.Fatalf("unexpected bot after the change %+v", bot)
	}
	if ok, _ := s.IsBotOwner("robo-id", "alice-id"); ok {
		t.Fatal("the earlier owner still manages the bot")
	}

	if err = s.GrantOwner("boss-id", OwnerFromOwner, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AssignBotOwner("boss-id", "alice-id", "boss"); !errors.Is(err, ErrBotIsServerOwner) {
		t.Fatal("a server owner became a bot", err)
	}
	if _, err = s.AssignBotOwner("bob-id", "alice-id", "boss"); !errors.Is(err, ErrBotManagesBots) {
		t.Fatal("an account that manages bots became a bot", err)
	}
	if _, err = s.AssignBotOwner("chain-id", "robo-id", "boss"); !errors.Is(err, ErrOwnerIsBot) {
		t.Fatal("a bot became an owner", err)
	}
	for i := 0; i < MaxBotsPerOwner; i++ {
		id := "bulk-" + string(rune('a'+i))
		if _, err = s.CreateUser(id, id, "hash"); err != nil {
			t.Fatal(err)
		}
		if _, err = s.AssignBotOwner(id, "carol-id", "boss"); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err = s.AssignBotOwner("chain-id", "carol-id", "boss"); !errors.Is(err, ErrBotLimit) {
		t.Fatal("assigned past the limit", err)
	}
}

func TestBotOwnerLinkFollowsAccountDeletion(t *testing.T) {
	ctx := context.Background()
	s := botsStore(t, "alice", "bob", "carol", "robo", "pal")
	if _, err := s.LinkBotOwner("robo-id", "alice-id", BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkBotOwner("pal-id", "alice-id", BotOwnerFromPassword, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.OfferBot("pal-id", "alice-id", "carol-id"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDeleting("alice-id"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.IsManagedBot("robo-id"); ok {
		t.Fatal("the bot of a deleted owner is still managed")
	}
	if ids, _ := s.BotIDsOwnedBy("alice-id"); len(ids) != 2 {
		t.Fatal("the orphans can't be found while the owner is deleted", ids)
	}
	if _, err := s.Bot(ctx, "robo-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("the bot of a deleted owner is loaded", err)
	}
	if created, err := s.LinkBotOwner("robo-id", "bob-id", BotOwnerFromPassword, "bob"); err != nil || !created {
		t.Fatal("another account can't link the orphan", created, err)
	}
	if err := s.DeleteAccount("alice-id", false); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.DB.QueryRow("SELECT count(*) FROM bot_owners WHERE owner_id='alice-id'").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("rows of the deleted owner stay", rows, err)
	}
	if err := s.DeleteAccount("robo-id", false); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow("SELECT count(*) FROM bot_owners WHERE bot_id='robo-id'").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("the row of the deleted bot stays", rows, err)
	}
	// A deleted account that was only offered a bot loses the offer; the owner stays.
	if err := s.OfferBot("pal-id", "alice-id", "carol-id"); !errors.Is(err, ErrNotFound) {
		t.Fatal("the deleted owner can still offer", err)
	}
	if _, err := s.LinkBotOwner("pal-id", "bob-id", BotOwnerFromPassword, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := s.OfferBot("pal-id", "bob-id", "carol-id"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount("carol-id", false); err != nil {
		t.Fatal(err)
	}
	bot, err := s.Bot(ctx, "pal-id")
	if err != nil || bot.Owner.ID != "bob-id" || bot.Offer != nil {
		t.Fatalf("the offer outlived the account it was made to %+v %v", bot, err)
	}
}

func TestManagedBotsDoNotExpire(t *testing.T) {
	s := botsStore(t, "alice", "robo", "plain", "gone", "deadbot")
	for _, bot := range []string{"robo", "deadbot"} {
		owner := "alice-id"
		if bot == "deadbot" {
			owner = "gone-id"
		}
		if _, err := s.LinkBotOwner(bot+"-id", owner, BotOwnerFromPassword, "x"); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-100 * 24 * time.Hour).UnixNano()
	if _, err := s.DB.Exec("UPDATE accounts SET last_seen_ns=? WHERE id IN ('robo-id','plain-id','deadbot-id','gone-id')", old); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchManagedBots(); err != nil {
		t.Fatal(err)
	}
	expired, err := s.ExpiredAccounts(time.Now().Add(-AccountRetention))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(expired, "robo-id") {
		t.Fatal("a bot with an active owner expired", expired)
	}
	if !slices.Contains(expired, "plain-id") {
		t.Fatal("a plain account didn't expire", expired)
	}
	if !slices.Contains(expired, "deadbot-id") {
		t.Fatal("a bot whose owner is also unseen stays", expired)
	}
}

func TestBotEventsListOnlyTheBotsRows(t *testing.T) {
	ctx := context.Background()
	s := botsStore(t, "alice")
	for _, e := range []OwnerEvent{
		{Actor: "alice", Action: "bot-link", Target: "robo", Outcome: "linked"},
		{Actor: "alice", Action: "bot-profile", Target: "robo", Reason: "displayName", Outcome: "saved"},
		{Actor: "alice", Action: "bot-profile", Target: "other", Outcome: "saved"},
		{Actor: "alice", Action: "owner-grant", Target: "robo", Outcome: "granted"},
	} {
		if err := s.RecordOwnerEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	events, err := s.BotEvents(ctx, "robo", 50)
	if err != nil || len(events) != 2 || events[0].Action != "bot-profile" || events[1].Action != "bot-link" {
		t.Fatal("unexpected events", events, err)
	}
}
