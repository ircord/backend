package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// A desktop app's confirmation hand-off is completed by a browser signed in to the same
// account with a confirmation of the browser's own session, and collected once, by the
// app's session only, as a confirmation of the app's session.
func TestConfirmHandoffGivesTheAppAConfirmationOfItsOwn(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	app := signedUp(t, s, "alice")
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	otherApp := loggedIn(t, s, forwarded("192.0.2.2"), "alice", "correct-horse")
	key := newTestDevice(app.Account.ID)
	addTestPasskey(t, s, app, key, "correct-horse")
	bob := signedUp(t, s, "bob")
	bobKey := newTestDevice(bob.Account.ID)
	addTestPasskey(t, s, bob, bobKey, "correct-horse")

	h, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID == "" || time.Until(h.ExpiresAt) > confirmHandoffLifetime || time.Until(h.ExpiresAt) < confirmHandoffLifetime-time.Minute {
		t.Fatalf("unexpected hand-off %+v", h)
	}

	// The browser page reads the stored action before asking for a passkey; another
	// account and an unknown ID read nothing.
	if v, err := s.ReadConfirmHandoff(browser, h.ID); err != nil {
		t.Fatal(err)
	} else if v.Action != ConfirmActionPassword || !v.ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatalf("read %+v for hand-off %+v", v, h)
	}
	if _, err := s.ReadConfirmHandoff(bob, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("another account read the hand-off: %v", err)
	}
	if _, err := s.ReadConfirmHandoff(browser, "made-up"); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("read a made-up hand-off: %v", err)
	}

	// Nothing to collect before the browser completes it.
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrConfirmHandoffPending) {
		t.Fatalf("collected an uncompleted hand-off: %v", err)
	}

	// Another account can't complete it, and its confirmation stays usable.
	bobConfirmed := confirmWith(t, s, bob, bobKey)
	if _, err := s.CompleteConfirmHandoff(bob, h.ID, ConfirmHandoffCompletion{Confirmation: bobConfirmed}); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("another account completed the hand-off: %v", err)
	}
	if err := s.prove(bob, "", bobConfirmed, ""); err != nil {
		t.Fatalf("a refused completion spent the other account's confirmation: %v", err)
	}

	// A confirmation of another session, or none, doesn't complete it, and the hand-off stays.
	appConfirmed := confirmWith(t, s, app, key)
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: appConfirmed}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("another session's confirmation completed the hand-off: %v", err)
	}
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: "made-up"}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("a made-up confirmation completed the hand-off: %v", err)
	}

	// The app's own session can't complete it, so it can't renew a confirmation it already
	// has. Its confirmation stays usable, and the hand-off stays uncompleted.
	ownConfirmed := confirmWith(t, s, app, key)
	if _, err := s.CompleteConfirmHandoff(app, h.ID, ConfirmHandoffCompletion{Confirmation: ownConfirmed}); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("the app's session completed its own hand-off: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrConfirmHandoffPending) {
		t.Fatalf("a refused completion completed the hand-off: %v", err)
	}
	if err := s.prove(app, "", ownConfirmed, ""); err != nil {
		t.Fatalf("a refused completion spent the app's confirmation: %v", err)
	}

	// The browser completes it with its own confirmation, once.
	browserConfirmed := confirmWith(t, s, browser, key)
	// The page learns the action from the server, not from the app's link.
	if done, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: browserConfirmed}); err != nil {
		t.Fatal(err)
	} else if done.Action != ConfirmActionPassword {
		t.Fatalf("completing returned action %q, want %q", done.Action, ConfirmActionPassword)
	}
	again := confirmWith(t, s, browser, key)
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: again}); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("a hand-off was completed twice: %v", err)
	}
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: browserConfirmed}); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("a spent confirmation was replayed: %v", err)
	}
	if _, err := s.ReadConfirmHandoff(browser, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("a completed hand-off was still readable: %v", err)
	}

	// Only the app's session collects it, and only once.
	if _, err := s.CollectConfirmHandoff(otherApp, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("another session collected the hand-off: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(browser, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("the browser collected the hand-off: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(bob, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("another account collected the hand-off: %v", err)
	}
	collected, err := s.CollectConfirmHandoff(app, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("a hand-off was collected twice: %v", err)
	}

	// The collected confirmation belongs to the app's session and is used once.
	if err := s.ChangePassword(context.Background(), otherApp, PasswordChange{Confirmation: collected.Confirmation, Password: "battery-staple"}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("another session used the collected confirmation: %v", err)
	}
	// It stands in for the password for the hand-off's action, once.
	collected = collectedConfirmation(t, s, app, browser, key, ConfirmActionPassword)
	if err := s.ChangePassword(context.Background(), app, PasswordChange{Confirmation: collected.Confirmation, Password: "battery-staple"}); err != nil {
		t.Fatalf("the collected confirmation couldn't set a new password: %v", err)
	}
	if err := s.ChangePassword(context.Background(), app, PasswordChange{Confirmation: collected.Confirmation, Password: "another-staple"}); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("a collected confirmation was used twice: %v", err)
	}
	if _, err := s.Login(httptest.NewRecorder(), forwarded("192.0.2.1"), Credentials{Username: "alice", Password: "battery-staple"}); err != nil {
		t.Fatal("the new password doesn't sign in", err)
	}
}

// collectedConfirmation runs a whole hand-off for action: the app starts it, the browser
// completes it and the app collects the result.
func collectedConfirmation(t *testing.T, s *Service, app, browser Principal, d *testDevice, action string) PasskeyConfirmation {
	t.Helper()
	h, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: confirmWith(t, s, browser, d)})
	if err != nil {
		t.Fatal(err)
	}
	if done.Action != action {
		t.Fatalf("completing returned action %q, want %q", done.Action, action)
	}
	c, err := s.CollectConfirmHandoff(app, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A collected confirmation works only for the action the app named when it started the
// hand-off. Every other use refuses it and spends it. Confirmations made in the browser keep
// working everywhere.
func TestConfirmHandoffConfirmationOnlyWorksForItsAction(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	app := signedUp(t, s, "alice")
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	otherApp := loggedIn(t, s, forwarded("192.0.2.2"), "alice", "correct-horse")
	key := newTestDevice(app.Account.ID)
	addTestPasskey(t, s, app, key, "correct-horse")
	challenge := challengeFor("app-secret-app-secret-app-secret-app-secret-0")

	// The action is required and must be one of the two.
	for _, action := range []string{"", "add-passkey", "Password"} {
		var invalid InvalidError
		if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: action}); !errors.As(err, &invalid) {
			t.Fatalf("started a hand-off for action %q: %v", action, err)
		}
	}

	// Each case runs a few passkey ceremonies; keep them under the per-minute limit.
	unlimit := func() {
		s.mu.Lock()
		delete(s.attempts, "ceremony "+app.Account.ID)
		s.mu.Unlock()
	}
	refused := func(what string, use func(confirmation string) error, action string) {
		t.Helper()
		unlimit()
		c := collectedConfirmation(t, s, app, browser, key, action)
		if err := use(c.Confirmation); !errors.Is(err, ErrConfirmationAction) {
			t.Fatalf("a %s confirmation was accepted to %s: %v", action, what, err)
		}
		// Refused, it is spent, so it can't be used afterwards for its own action either.
		var err error
		if action == ConfirmActionPassword {
			err = s.ChangePassword(context.Background(), app, PasswordChange{Confirmation: c.Confirmation, Password: "battery-staple"})
		} else {
			err = s.DeleteOwn(app, "", c.Confirmation)
		}
		if !errors.Is(err, ErrConfirmation) {
			t.Fatalf("a refused %s confirmation was still usable: %v", action, err)
		}
	}
	changePassword := func(c string) error {
		return s.ChangePassword(context.Background(), app, PasswordChange{Confirmation: c, Password: "battery-staple"})
	}
	deleteAccount := func(c string) error { return s.DeleteOwn(app, "", c) }
	addPasskey := func(c string) error {
		_, err := s.PasskeyRegistrationOptions(app, PasskeyProof{Confirmation: c})
		return err
	}
	signInApp := func(c string) error {
		_, err := s.StartHandoff(app, HandoffStart{Challenge: challenge, Confirmation: c})
		return err
	}

	refused("delete the account", deleteAccount, ConfirmActionPassword)
	refused("change the password", changePassword, ConfirmActionDeleteAccount)
	for _, action := range []string{ConfirmActionPassword, ConfirmActionDeleteAccount} {
		refused("add a passkey", addPasskey, action)
		refused("sign a desktop app in", signInApp, action)
	}

	// A collected confirmation can't complete another app's hand-off, which would renew it
	// as a confirmation for another action. The hand-off stays uncompleted.
	unlimit()
	h, err := s.StartConfirmHandoff(otherApp, ConfirmHandoffStart{Action: ConfirmActionDeleteAccount})
	if err != nil {
		t.Fatal(err)
	}
	c := collectedConfirmation(t, s, app, browser, key, ConfirmActionPassword)
	if _, err := s.CompleteConfirmHandoff(app, h.ID, ConfirmHandoffCompletion{Confirmation: c.Confirmation}); !errors.Is(err, ErrConfirmationAction) {
		t.Fatalf("a collected confirmation completed a hand-off: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(otherApp, h.ID); !errors.Is(err, ErrConfirmHandoffPending) {
		t.Fatalf("a refused completion completed the hand-off: %v", err)
	}

	// Confirmations made with a passkey on the session itself are unchanged: they work for
	// each of these.
	unlimit()
	if err := addPasskey(confirmWith(t, s, app, key)); err != nil {
		t.Fatalf("a passkey confirmation couldn't start adding a passkey: %v", err)
	}
	if err := signInApp(confirmWith(t, s, app, key)); err != nil {
		t.Fatalf("a passkey confirmation couldn't issue a desktop sign-in code: %v", err)
	}

	// The matching action accepts a collected confirmation.
	if err := changePassword(collectedConfirmation(t, s, app, browser, key, ConfirmActionPassword).Confirmation); err != nil {
		t.Fatalf("a password confirmation couldn't change the password: %v", err)
	}
	// Changing the password signed the browser out.
	unlimit()
	browser = loggedIn(t, s, forwarded("192.0.2.1"), "alice", "battery-staple")
	if err := deleteAccount(collectedConfirmation(t, s, app, browser, key, ConfirmActionDeleteAccount).Confirmation); err != nil {
		t.Fatalf("a delete-account confirmation couldn't delete the account: %v", err)
	}
}

func TestConfirmHandoffExpires(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	app := signedUp(t, s, "alice")
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	key := newTestDevice(app.Account.ID)
	addTestPasskey(t, s, app, key, "correct-horse")
	expire := func(id string) {
		s.pendingMu.Lock()
		h := s.confirmHandoffs[id]
		h.expires = time.Now().Add(-time.Second)
		s.confirmHandoffs[id] = h
		s.pendingMu.Unlock()
	}

	// An expired hand-off can't be completed, and the browser's confirmation stays.
	h, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword})
	if err != nil {
		t.Fatal(err)
	}
	expire(h.ID)
	confirmed := confirmWith(t, s, browser, key)
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: confirmed}); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("an expired hand-off was completed: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("an expired hand-off was collected: %v", err)
	}
	if _, err := s.ReadConfirmHandoff(browser, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("an expired hand-off was readable: %v", err)
	}

	// A completed hand-off that expired before the app collected it gives nothing.
	h, err = s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: confirmed}); err != nil {
		t.Fatal(err)
	}
	expire(h.ID)
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrConfirmHandoffGone) {
		t.Fatalf("an expired completed hand-off was collected: %v", err)
	}

	// A collected confirmation expires like one made in the browser.
	c := collectedConfirmation(t, s, app, browser, key, ConfirmActionDeleteAccount)
	s.pendingMu.Lock()
	v := s.confirmations[c.Confirmation]
	v.expires = time.Now().Add(-time.Second)
	s.confirmations[c.Confirmation] = v
	s.pendingMu.Unlock()
	if err := s.DeleteOwn(app, "", c.Confirmation); !errors.Is(err, ErrConfirmation) {
		t.Fatalf("an expired collected confirmation deleted the account: %v", err)
	}
}

func TestConfirmHandoffNeedsAPasskeyAndASignedInApp(t *testing.T) {
	s, _ := passkeyService(t, Options{})
	app := signedUp(t, s, "alice")
	if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword}); !errors.Is(err, ErrNoPasskeys) {
		t.Fatalf("an account without passkeys started a hand-off: %v", err)
	}
	browser := loggedIn(t, s, forwarded("192.0.2.1"), "alice", "correct-horse")
	key := newTestDevice(app.Account.ID)
	addTestPasskey(t, s, app, key, "correct-horse")

	for i := 0; i < confirmHandoffsPerAccount; i++ {
		if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword}); !errors.Is(err, ErrConfirmHandoffLimit) {
		t.Fatalf("started more hand-offs than the bound: %v", err)
	}
	s.pendingMu.Lock()
	for id := range s.confirmHandoffs {
		delete(s.confirmHandoffs, id)
	}
	s.pendingMu.Unlock()

	// A signed-out app can't collect what the browser completed.
	h, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteConfirmHandoff(browser, h.ID, ConfirmHandoffCompletion{Confirmation: confirmWith(t, s, browser, key)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(app.Account.ID, app.Session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CollectConfirmHandoff(app, h.ID); !errors.Is(err, ErrSession) {
		t.Fatalf("a signed-out app collected a confirmation: %v", err)
	}
}

func TestConfirmHandoffWhenPasskeysAreOff(t *testing.T) {
	s, _ := hardeningService(t, Options{})
	app := signedUp(t, s, "alice")
	if _, err := s.StartConfirmHandoff(app, ConfirmHandoffStart{Action: ConfirmActionPassword}); !errors.Is(err, ErrPasskeysOff) {
		t.Fatalf("started a hand-off with passkeys off: %v", err)
	}
	if _, err := s.ReadConfirmHandoff(app, "x"); !errors.Is(err, ErrPasskeysOff) {
		t.Fatalf("read a hand-off with passkeys off: %v", err)
	}
	if _, err := s.CompleteConfirmHandoff(app, "x", ConfirmHandoffCompletion{Confirmation: "y"}); !errors.Is(err, ErrPasskeysOff) {
		t.Fatalf("completed a hand-off with passkeys off: %v", err)
	}
	if _, err := s.CollectConfirmHandoff(app, "x"); !errors.Is(err, ErrPasskeysOff) {
		t.Fatalf("collected a hand-off with passkeys off: %v", err)
	}
}
