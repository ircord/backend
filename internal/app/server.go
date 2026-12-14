// Package app owns the long-lived backend and its exclusive data directory.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	_ "time/tzdata"

	"ircord/backend/internal/activity"
	"ircord/backend/internal/admin"
	"ircord/backend/internal/api"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/buildinfo"
	"ircord/backend/internal/emotes"
	"ircord/backend/internal/ergo"
	"ircord/backend/internal/filehost"
	"ircord/backend/internal/irc"
	"ircord/backend/internal/model"
	"ircord/backend/internal/push"
	"ircord/backend/internal/remotemedia"
	"ircord/backend/internal/storage"
	"ircord/backend/internal/voice"
)

func Run(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	// Validate credentials before acquiring storage or starting IRC.
	token, err := admin.LoadToken(os.Getenv("IRCORD_ADMIN_TOKEN"), os.Getenv("IRCORD_ADMIN_TOKEN_FILE"))
	if err != nil {
		return err
	}
	verifier, err := admin.NewVerifier(token)
	if err != nil {
		return err
	}
	associated, err := ergo.FromEnvironment(os.Getenv)
	if err != nil {
		return err
	}
	if associated != nil {
		defer associated.Close()
	}
	if cfg.fileHost.serve && (associated == nil || os.Getenv("IRCORD_ERGO_ACCOUNTS") == "false") {
		// The file host takes an IRC login for the account of the same name here, which is
		// the same person only when this server's accounts are the IRC server's accounts.
		return fmt.Errorf("IRCORD_FILEHOST_SERVE needs the associated Ergo server, which checks the passwords, with IRCORD_ERGO_ACCOUNTS not set to false")
	}
	dataDir := cfg.dataDir
	store, err := storage.Open(dataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	if !cfg.irc.ServerList.HasWebIRC() {
		if err := store.ClearOrigins(); err != nil {
			return err
		}
	}
	mediaCtx, stopMedia := context.WithCancel(ctx)
	mediaDone := cfg.media.StartCache(mediaCtx, store.DB)
	defer func() { stopMedia(); <-mediaDone }()
	ircOptions := cfg.irc
	ircOptions.Store = store
	if err := savedE2EE(ctx, store, &ircOptions); err != nil {
		return err
	}
	if err := savedChannelTags(ctx, store); err != nil {
		return err
	}
	publicURL, blob := cfg.publicURL, cfg.blob
	files, err := filehost.New(filehost.Options{Store: store, Blob: blob, AvatarBlob: filehost.Local{Root: filepath.Join(dataDir, "avatars")}, PublicURL: strings.TrimRight(publicURL.String(), "/"), Client: irc.HTTPClientTimeout(ircOptions.AllowPrivate, irc.UploadTimeout), TrustedHosts: strings.Split(os.Getenv("IRCORD_FILEHOST_TRUSTED_HOSTS"), ","), QuotaBytes: cfg.uploads.quotaBytes, QuotaFiles: cfg.uploads.quotaFiles})
	if err != nil {
		return err
	}
	// Emote images share the configured file storage, under their own keys and lifecycle.
	// With file hosting disabled they use the same local directory as local storage, so
	// switching between local and disabled keeps them.
	emoteBlob := blob
	if emoteBlob == nil {
		emoteBlob = filehost.Local{Root: filepath.Join(dataDir, "uploads")}
	}
	catalog, err := emotes.Open(emotes.Options{Store: store, Blob: emoteBlob, PublicURL: strings.TrimRight(publicURL.String(), "/"), Client: irc.HTTPClient(ircOptions.AllowPrivate)})
	if err != nil {
		return err
	}
	// Profile pictures on other servers are cached here and drawn from this server's own address.
	remote, err := remotemedia.New(remotemedia.Options{DB: store.DB, Dir: filepath.Join(dataDir, "remote-media"), Key: store.DeriveKey("remote-media/v1"), PublicURL: publicURL.String()})
	if err != nil {
		return err
	}
	ircOptions.Pictures = remote.Src
	var pushes *push.Service
	if cfg.pushSubject != "" && cfg.webPush {
		pushes, err = push.New(push.Options{Store: store, DataDir: dataDir, Subject: cfg.pushSubject})
		if err != nil {
			return err
		}
		defer pushes.Close()
	}
	ircOptions.Push = pushes
	intervals, err := activity.NewSQLStore(store.DB)
	if err != nil {
		return err
	}
	routerOptions := activity.Options{Store: intervals, Devices: store}
	if pushes != nil {
		routerOptions.Push = pushes
	}
	router := activity.New(routerOptions)
	ircOptions.Router = router
	ircOptions.Files = files
	ircOptions.DisableAutoRegistration = os.Getenv("IRCORD_REGISTER_CREATED_CHANNELS") == "false"
	if associated != nil && os.Getenv("IRCORD_ERGO_ACCOUNTS") != "false" {
		ircOptions.AssociatedServer = associated
		if home, err := homeNetwork(associated.Server()); err == nil {
			ircOptions.Home = home
		}
		login, err := moderationLogin(os.Getenv)
		if err != nil {
			return err
		}
		ircOptions.Moderation = login
		switch {
		case login == nil:
			slog.Info("Server-owner moderation (deleting messages, marking bots) is off: no moderation operator is configured")
		case ircOptions.Home.ID == "":
			slog.Warn("Server-owner moderation (deleting messages, marking bots) is off: the associated server address is not a host and port")
		default:
			slog.Info("Server-owner moderation (deleting messages, marking bots) is on", "operator", login.Operator)
		}
	} else if os.Getenv("IRCORD_ERGO_MODERATION_OPERATOR") != "" || os.Getenv("IRCORD_ERGO_MODERATION_PASSWORD_FILE") != "" {
		slog.Warn("Server-owner moderation (deleting messages, marking bots) is off: it needs an associated Ergo server with accounts enabled")
	}
	var originService atomic.Pointer[auth.Service]
	if ircOptions.ServerList.HasWebIRC() {
		cfg.auth.TrackOrigins = true
		ircOptions.Origin = func(owner string) (string, error) {
			sessions := originService.Load()
			if sessions == nil {
				return "", nil
			}
			return sessions.Origin(owner)
		}
	}
	manager := irc.New(ircOptions)
	defer manager.Close()
	files.UseCredentials(func(owner, network string) (string, string, error) {
		_, _, user, password, err := manager.FilehostConfig(owner, network)
		return user, password, err
	})
	router.SetSource(manager)
	authOptions := cfg.auth
	if associated != nil && os.Getenv("IRCORD_ERGO_ACCOUNTS") != "false" {
		home, err := homeNetwork(associated.Server())
		if err != nil {
			return err
		}
		authOptions.Accounts = associated
		authOptions.OnboardingNetworkID = home.ID
		authOptions.Provision = func(owner, username, password string) error {
			cfg := home
			cfg.AutoJoin = signupChannels(store, home.AutoJoin)
			cfg.Nick = username
			cfg.Auth = &model.AuthInput{Method: "sasl-plain", Account: username, Password: &password}
			return manager.ProvisionHome(owner, cfg)
		}
		// A bot that an owner added doesn't join the default channels.
		authOptions.ProvisionBot = func(owner, username, password string) error {
			cfg := home
			cfg.AutoJoin = nil
			cfg.Nick = username
			cfg.Auth = &model.AuthInput{Method: "sasl-plain", Account: username, Password: &password}
			return manager.ProvisionHome(owner, cfg)
		}
		authOptions.PasswordChanged = func(owner, password string) error {
			var username string
			if err := store.DB.QueryRow("SELECT username FROM accounts WHERE id=? AND deleted=0", owner).Scan(&username); err != nil {
				return err
			}
			return manager.UpdateHomePassword(owner, home, username, password)
		}
	}
	authOptions.SetDisplayName = func(owner, name string) error {
		var err error
		if authOptions.OnboardingNetworkID != "" {
			_, err = manager.SetNetworkProfile(owner, authOptions.OnboardingNetworkID, model.Profile{DisplayName: &name})
		} else {
			_, err = manager.SetProfile(owner, model.Profile{DisplayName: &name})
		}
		return err
	}
	authOptions.BeforeDelete = func(owner string) error {
		// Dropping the owner forgets their IRC logins, which deleting their files on
		// a network's file host needs.
		logins := manager.FilehostLogins(owner)
		if err := manager.DropOwner(owner); err != nil {
			return err
		}
		router.Forget(owner)
		// Each file on a network's file host is a request of its own. The person is waiting,
		// so this does what it can in a minute; the hourly cleanup of deleted accounts
		// retries the rest with the logins kept above.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := files.DeleteAccountUsing(ctx, owner, logins); err != nil {
			return err
		}
		manager.ForgetFilehostLogins(owner)
		return nil
	}
	authOptions.SessionEnded = router.EndSession
	authOptions.SignedOut = manager.SignOut
	authOptions.BotOrphaned = func(bot string) { manager.SetManagedBot(bot, false) }
	authOptions.SignedIn = manager.SignIn
	sessions := auth.New(store, authOptions)
	// auth.New logs on its own when it refuses a passkey configuration.
	switch {
	case authOptions.Passkeys == nil:
		slog.Info("Passkeys are off: " + cfg.passkeysOff)
	case sessions.PasskeysEnabled():
		slog.Info("Passkeys are on", "domain", authOptions.Passkeys.RPID, "origins", authOptions.Passkeys.Origins)
	}
	originService.Store(sessions)
	defer sessions.Close()
	// Account cleanup runs in the background (below) so that deletions waiting on unreachable
	// file storage never delay startup.
	// Server owners named in IRCORD_OWNERS (#165). A name only ever resolves to an account that
	// already existed when it was first configured; other owners are granted in Administration.
	unresolved, configuredBots, err := store.ApplyConfiguredOwners(strings.Split(os.Getenv("IRCORD_OWNERS"), ","))
	if err != nil {
		return err
	}
	for _, name := range configuredBots {
		slog.Warn("IRCORD_OWNERS names a bot account that someone manages; a bot can't be a server owner, so it is skipped", "username", name)
	}
	for _, name := range unresolved {
		slog.Warn("IRCORD_OWNERS names an account that didn't exist when it was configured; grant it with the admin API instead", "username", name)
	}
	// Managed bots are known before their connections start.
	managedBots, err := store.ManagedBotIDs()
	if err != nil {
		return err
	}
	for _, bot := range managedBots {
		manager.SetManagedBot(bot, true)
	}
	if err = manager.Restore(); err != nil {
		return err
	}
	for _, owner := range manager.Owners() {
		router.Track(owner)
	}
	router.Start()
	defer router.Close()
	voiceRooms, err := voice.New(cfg.voice, publicURL, manager.NotifyVoiceRoster, store.SessionActive)
	if err != nil {
		return err
	}
	if voiceRooms != nil {
		var legacyScope string
		if home := ircOptions.Home; home.ID != "" {
			legacyScope = fmt.Sprintf("%s:%d/%t", strings.ToLower(home.Host), home.Port, home.TLS)
		}
		if err := voiceRooms.OpenCatalog(ctx, store, legacyScope); err != nil {
			return fmt.Errorf("open voice channel catalog: %w", err)
		}
	}
	app := api.New(manager, api.Options{Media: cfg.media, Store: store, Files: files, Emotes: catalog, RemoteMedia: remote, DisableCustomCSS: !cfg.customCSS, Push: pushes, Activity: router, Auth: sessions, Origins: cfg.origins, Admin: verifier, Build: buildinfo.Current(), Ergo: associated, PublicURL: publicURL.String(), FileHost: api.FileHostOptions{Serve: cfg.fileHost.serve, Accounts: cfg.fileHost.accounts}, NetworkMessageUploads: cfg.fileHost.messageUploads == messageUploadsNetwork, Voice: voiceRooms})
	server := &http.Server{Addr: cfg.listen, Handler: app.Handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 32768}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if voiceRooms != nil {
		voiceDone := make(chan struct{})
		go func() { defer close(voiceDone); voiceRooms.Run(ctx) }()
		defer func() { stop(); <-voiceDone }()
	}
	// A pending credential change can wait on Ergo even when IRCord is ready to serve.
	recoveryDone := make(chan struct{})
	defer func() { stop(); <-recoveryDone }()
	go func() {
		defer close(recoveryDone)
		recoverCredentials := func() {
			if err := sessions.RecoverCredentials(ctx); err != nil && ctx.Err() == nil {
				slog.Error("Credential recovery failed", "error", err)
			}
		}
		recoverCredentials()
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				recoverCredentials()
			}
		}
	}()
	cleanupDone := make(chan struct{})
	backfillDone := make(chan struct{})
	defer func() { stop(); <-backfillDone }()
	go func() {
		defer close(backfillDone)
		store.BackfillLinks(ctx, 200*time.Millisecond, func(err error) {
			slog.Error("Indexing stored history for search and links failed; retrying", "error", err)
		})
	}()
	go func() {
		defer close(cleanupDone)
		pruneAccounts := func() {
			if err := sessions.PruneExpired(); err != nil {
				slog.Error("Account cleanup failed", "error", err)
			}
		}
		pruneAccounts()
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pruneAccounts()
				if err := store.PruneChannelCache(time.Now().Add(-24 * time.Hour)); err != nil {
					slog.Error("Channel cache cleanup failed", "error", err)
				}
				if err := store.PruneEvents(time.Now().Add(-30 * 24 * time.Hour)); err != nil {
					slog.Error("Event retention cleanup failed", "error", err)
				}
				if err := store.PruneInbox(time.Now()); err != nil {
					slog.Error("Inbox retention cleanup failed", "error", err)
				}
				removed, err := files.SweepUnused(ctx, cfg.uploads.unusedAfter)
				if removed > 0 {
					slog.Info("Removed uploads that were never sent", "files", removed)
				}
				if err != nil && ctx.Err() == nil {
					slog.Error("Removing unused uploads failed for some files; retrying next hour", "error", err)
				}
			}
		}
	}()
	err = serve(ctx, server)
	stop()
	<-cleanupDone
	return err
}
