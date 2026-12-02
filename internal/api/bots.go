package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"ircord/backend/internal/auth"
	"ircord/backend/internal/filehost"
	"ircord/backend/internal/irc"
	"ircord/backend/internal/model"
	"ircord/backend/internal/storage"
)

// Bot accounts and the accounts that manage them. A managed bot is an ordinary IRCord account
// with one owner. The owner acts through the routes below, with their own session: each route
// checks the link, then runs the existing account code for the bot's account ID. The signed-in
// principal stays the owner, so every authorization check and audit entry names the real person.

// BotAccount is a bot as its owner, and server owners, see it.
type BotAccount struct {
	ID        string            `json:"id"`
	Username  string            `json:"username"`
	CreatedAt time.Time         `json:"createdAt"`
	Sessions  int               `json:"sessions" minimum:"0" doc:"IRCord sign-ins of the bot account that are still valid."`
	Owner     storage.BotOwner  `json:"owner"`
	Offer     *storage.BotOffer `json:"offer,omitempty" doc:"A hand-over the owner offered that is not answered yet."`
	NetworkID string            `json:"networkId,omitempty" doc:"The bot's connection to the associated IRC server, for its profile and uploads. Absent when it has none."`
	Status    string            `json:"status,omitempty" doc:"State of that connection, as in Network.status."`
	Profile   *model.Member     `json:"profile,omitempty" doc:"The bot's profile on the associated IRC server."`
}

// BotHandover names the account a bot is offered to, with the owner's own proof of identity.
type BotHandover struct {
	Username     string `json:"username" minLength:"1" maxLength:"64" doc:"Username of the account that should manage the bot."`
	Current      string `json:"current,omitempty" maxLength:"256" writeOnly:"true" doc:"Your own current password. Needed unless confirmation is given."`
	Confirmation string `json:"confirmation,omitempty" maxLength:"64" writeOnly:"true" doc:"A passkey confirmation, or one a desktop app collected from a browser for the bot-handover action, in place of your password."`
}

// BotDeletion confirms deleting a bot the signed-in account manages.
type BotDeletion struct {
	Password     string `json:"password,omitempty" maxLength:"256" writeOnly:"true" doc:"Your own current password. Needed unless confirmation is given."`
	Confirmation string `json:"confirmation,omitempty" maxLength:"64" writeOnly:"true" doc:"A passkey confirmation from POST /api/v1/auth/passkeys/confirmation, or one a desktop app collected from a browser for the bot-delete action, in place of your password."`
}

// BotOfferView is a bot that its owner offered to the signed-in account.
type BotOfferView struct {
	BotID     string        `json:"botId"`
	Username  string        `json:"username"`
	From      string        `json:"from" doc:"Username of the current owner."`
	OfferedAt time.Time     `json:"offeredAt"`
	ExpiresAt time.Time     `json:"expiresAt"`
	Profile   *model.Member `json:"profile,omitempty"`
}

// BotAssignment names the account a server owner makes a bot's owner.
type BotAssignment struct {
	Bot    string `json:"bot" minLength:"1" maxLength:"64" doc:"Username of the bot account. It must have an account on this server."`
	Owner  string `json:"owner" minLength:"1" maxLength:"64" doc:"Username of the account that should manage the bot."`
	Reason string `json:"reason,omitempty" maxLength:"500"`
}

const (
	botAction       = "bot-link"
	botHandover     = "bot-handover"
	botAssignAction = "bot-assign"
	botUnlink       = "bot-unlink"
)

var errStorageUnavailable = huma.Error503ServiceUnavailable("account storage is unavailable")

// asBot makes a request act on the bot's account: the account-scoped code reads the account
// from owner(ctx). principal(ctx) is unchanged and stays the owner.
func asBot(ctx context.Context, botID string) context.Context {
	return context.WithValue(ctx, ownerKey{}, botID)
}

// ownedBot returns the signed-in account and the bot it manages. Everyone else gets the same
// 404 as for a bot that doesn't exist.
func (s *Server) ownedBot(ctx context.Context, botID string) (auth.Principal, storage.Bot, error) {
	p := principal(ctx)
	managed, err := s.options.Store.IsBotOwner(botID, p.Account.ID)
	if err != nil {
		return p, storage.Bot{}, errStorageUnavailable
	}
	if !managed {
		return p, storage.Bot{}, huma.Error404NotFound("That bot doesn’t exist.")
	}
	bot, err := s.options.Store.Bot(ctx, botID)
	if errors.Is(err, storage.ErrNotFound) {
		return p, storage.Bot{}, huma.Error404NotFound("That bot doesn’t exist.")
	}
	if err != nil {
		return p, storage.Bot{}, errStorageUnavailable
	}
	return p, bot, nil
}

// botProfile reads the bot's connection to the associated IRC server: its ID, state and profile.
func (s *Server) botProfile(botID string) (networkID, status string, profile *model.Member) {
	home := s.Manager.HomeNetworkID()
	if home == "" {
		return "", "", nil
	}
	member, err := s.Manager.NetworkProfile(botID, home)
	if err != nil {
		return "", "", nil
	}
	member = member.WithPictures(s.pictures())
	if network, err := s.Manager.Network(botID, home); err == nil {
		status = network.Status
	}
	return home, status, &member
}

func (s *Server) botView(bot storage.Bot) BotAccount {
	networkID, status, profile := s.botProfile(bot.ID)
	return BotAccount{ID: bot.ID, Username: bot.Username, CreatedAt: bot.CreatedAt, Sessions: bot.Sessions, Owner: bot.Owner, Offer: bot.Offer, NetworkID: networkID, Status: status, Profile: profile}
}

// botError maps a bot refusal to an HTTP problem. A wrong bot password is never a 401: clients
// treat 401 as "signed out".
func botError(err error) error {
	switch {
	case errors.Is(err, auth.ErrBotProof), errors.Is(err, auth.ErrBotCreation):
		return huma.Error403Forbidden(capitalize(err.Error()))
	case errors.Is(err, storage.ErrBotIsServerOwner), errors.Is(err, storage.ErrBotManagesBots), errors.Is(err, storage.ErrOwnerIsBot), errors.Is(err, storage.ErrBotHasOwner), errors.Is(err, storage.ErrBotLimit):
		return huma.Error409Conflict(capitalize(err.Error()))
	case errors.Is(err, storage.ErrNotFound):
		return huma.Error404NotFound("That account doesn’t exist.")
	}
	return authError(err)
}

// proofRefused reports whether the account's own proof of identity, or its input, was refused.
func proofRefused(err error) bool {
	var invalid auth.InvalidError
	return errors.Is(err, auth.ErrWrongPassword) || errors.Is(err, auth.ErrConfirmation) || errors.Is(err, auth.ErrConfirmationAction) || errors.Is(err, auth.ErrLimited) || errors.As(err, &invalid)
}

// releaseBot ends the management of a bot: its connection stops being kept on, and goes off
// unless the bot is signed in somewhere.
func (s *Server) releaseBot(botID string) {
	s.Manager.SetManagedBot(botID, false)
	s.options.Auth.ReleaseBot(botID)
}

// changedFields lists the top-level keys of a JSON request body, sorted. It never has values.
func changedFields(raw []byte) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// managedBy names the account that manages the bot behind account, for a profile card. Only the
// home network has managed bots, so another network answers nil.
func (s *Server) managedBy(ctx context.Context, viewer, networkID, account string) *model.BotManager {
	if account == "" || s.options.Store == nil || !s.Manager.IsHomeNetwork(viewer, networkID) {
		return nil
	}
	manager, ok, err := s.options.Store.BotOwnerByUsername(ctx, account)
	if err != nil || !ok {
		return nil
	}
	out := &model.BotManager{Username: manager.Username}
	if member, ok := s.Manager.MemberForAccount(viewer, networkID, manager.Username); ok {
		member = member.WithPictures(s.pictures())
		out.Member = &member
	}
	return out
}

// botCapability tells what the signed-in account may do with bots, or nil when nothing.
func (s *Server) botCapability(accountID string) *model.BotCapability {
	if s.options.Auth == nil || s.options.Store == nil || s.Manager.HomeNetworkID() == "" {
		return nil
	}
	if managed, err := s.options.Store.IsManagedBot(accountID); err != nil || managed {
		return nil
	}
	return &model.BotCapability{CanCreate: s.mayCreateBots(accountID), MaxBots: storage.MaxBotsPerOwner}
}

// mayCreateBots reports whether adding a bot may create an account that doesn't exist yet: when
// sign-up is on and needs no registration key, or the account is a server owner. A bot account
// is a new account, so it follows the same gate as sign-up.
func (s *Server) mayCreateBots(accountID string) bool {
	policy := s.options.Auth.RegistrationPolicy()
	if policy.RegistrationEnabled && !policy.RegistrationKeyRequired {
		return true
	}
	owner, err := s.options.Store.IsOwner(accountID)
	return err == nil && owner
}

// noHomeNetwork refuses a profile route when the server has no associated IRC server, where a
// bot's profile lives.
func (s *Server) noHomeNetwork() error {
	if s.Manager.HomeNetworkID() == "" {
		return huma.Error409Conflict("This server has no associated IRC server, so a bot has no profile to change here.")
	}
	return nil
}

func (s *Server) registerBots(router chi.Router) {
	if s.options.Auth == nil || s.options.Store == nil {
		return
	}
	store := s.options.Store
	huma.Register(s.API, huma.Operation{OperationID: "list-bots", Method: http.MethodGet, Path: "/api/v1/bots", Summary: "List the bots you manage"}, func(ctx context.Context, _ *struct{}) (*Output[Items[BotAccount]], error) {
		bots, err := store.BotsOf(ctx, principal(ctx).Account.ID)
		if err != nil {
			return nil, errStorageUnavailable
		}
		out := make([]BotAccount, 0, len(bots))
		for _, bot := range bots {
			out = append(out, s.botView(bot))
		}
		return result(Items[BotAccount]{out}, nil)
	})
	huma.Register(s.API, huma.Operation{OperationID: "link-bot", Method: http.MethodPost, Path: "/api/v1/bots", MaxBodyBytes: 4096, Summary: "Manage a bot account",
		Description: "Adds a bot to the bots you manage, after proving the bot's password. A bot that already has an owner can't be added: its owner hands it over. When no account has the username and registration is on and needs no registration key, or you are a server owner, the account is created, on the associated IRC server too. 403 means the bot's password is wrong, or an account can't be created. A wrong bot password is never a 401. 409 means the bot has an owner or the rules refuse the link. At most 10 tries every 15 minutes."},
		func(ctx context.Context, in *struct{ Body auth.BotLink }) (*Output[BotAccount], error) {
			return s.linkBot(ctx, in.Body)
		})
	huma.Register(s.API, huma.Operation{OperationID: "get-bot", Method: http.MethodGet, Path: "/api/v1/bots/{botId}", Summary: "Read a bot you manage"}, func(ctx context.Context, in *struct {
		BotID string `path:"botId" maxLength:"100"`
	}) (*Output[BotAccount], error) {
		_, bot, err := s.ownedBot(ctx, in.BotID)
		if err != nil {
			return nil, err
		}
		return result(s.botView(bot), nil)
	})
	huma.Register(s.API, huma.Operation{OperationID: "get-bot-profile", Method: http.MethodGet, Path: "/api/v1/bots/{botId}/profile", Summary: "Read the profile of a bot you manage"}, func(ctx context.Context, in *struct {
		BotID string `path:"botId" maxLength:"100"`
	}) (*Output[irc.Member], error) {
		_, bot, err := s.ownedBot(ctx, in.BotID)
		if err != nil {
			return nil, err
		}
		if err = s.noHomeNetwork(); err != nil {
			return nil, err
		}
		return s.memberResult(s.Manager.NetworkProfile(bot.ID, s.Manager.HomeNetworkID()))
	})
	huma.Register(s.API, huma.Operation{OperationID: "update-bot-profile", Method: http.MethodPatch, Path: "/api/v1/bots/{botId}/profile", Summary: "Change the profile of a bot you manage",
		Description: "The same body and rules as PATCH /api/v1/networks/{id}/profile, applied to the bot's profile on the associated IRC server. The change reaches IRC through the bot's own connection."},
		func(ctx context.Context, in *struct {
			BotID   string `path:"botId" maxLength:"100"`
			Body    ProfileUpdate
			RawBody []byte
		}) (*Output[irc.Member], error) {
			actor, bot, err := s.ownedBot(ctx, in.BotID)
			if err != nil {
				return nil, err
			}
			if err = s.noHomeNetwork(); err != nil {
				return nil, err
			}
			member, err := s.profile(asBot(ctx, bot.ID), s.Manager.HomeNetworkID(), &ProfileInput{Body: in.Body, RawBody: in.RawBody})
			outcome := "saved"
			if err != nil {
				outcome = "failed"
			}
			s.audit(actor, "bot-profile", bot.Username, changedFields(in.RawBody), outcome)
			return s.memberResult(member, err)
		})
	huma.Register(s.API, huma.Operation{OperationID: "set-bot-password", Method: http.MethodPost, Path: "/api/v1/bots/{botId}/password", MaxBodyBytes: 4096, Summary: "Set a new password for a bot you manage",
		Description: "Needs your own password, or a passkey confirmation in its place. Signs the bot out of IRCord everywhere and removes its passkeys. The bot's program needs the new password the next time it connects. 403 means your own password is wrong, or the confirmation expired or was collected from a browser for another action."},
		func(ctx context.Context, in *struct {
			BotID string `path:"botId" maxLength:"100"`
			Body  auth.BotPasswordChange
		}) (*Output[auth.PasswordResetResult], error) {
			actor, bot, err := s.ownedBot(ctx, in.BotID)
			if err != nil {
				return nil, err
			}
			out, err := s.options.Auth.SetBotPassword(ctx, actor, bot, in.Body)
			if err != nil {
				if proofRefused(err) {
					s.audit(actor, "bot-password", bot.Username, "", "refused")
				}
				return nil, authError(err)
			}
			return result(out, nil)
		})
	huma.Register(s.API, huma.Operation{OperationID: "bot-activity", Method: http.MethodGet, Path: "/api/v1/bots/{botId}/activity", Summary: "See who changed what on a bot you manage"}, func(ctx context.Context, in *struct {
		BotID string `path:"botId" maxLength:"100"`
		Limit int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
	}) (*Output[Items[storage.OwnerEvent]], error) {
		_, bot, err := s.ownedBot(ctx, in.BotID)
		if err != nil {
			return nil, err
		}
		events, err := store.BotEvents(ctx, bot.Username, in.Limit)
		if err != nil {
			return nil, errStorageUnavailable
		}
		return result(Items[storage.OwnerEvent]{events}, nil)
	})
	huma.Register(s.API, huma.Operation{OperationID: "offer-bot", Method: http.MethodPost, Path: "/api/v1/bots/{botId}/handover", MaxBodyBytes: 4096, Summary: "Offer a bot you manage to another account",
		Description: "Needs your own password, or a passkey confirmation in its place. The other account accepts the offer in 7 days, or it ends. A new offer replaces an earlier one."},
		func(ctx context.Context, in *struct {
			BotID string `path:"botId" maxLength:"100"`
			Body  BotHandover
		}) (*Output[BotAccount], error) {
			return s.offerBot(ctx, in.BotID, in.Body)
		})
	huma.Register(s.API, huma.Operation{OperationID: "cancel-bot-offer", Method: http.MethodDelete, Path: "/api/v1/bots/{botId}/handover", DefaultStatus: http.StatusNoContent, Summary: "Withdraw the offer of a bot you manage"}, func(ctx context.Context, in *struct {
		BotID string `path:"botId" maxLength:"100"`
	}) (*struct{}, error) {
		actor, bot, err := s.ownedBot(ctx, in.BotID)
		if err != nil {
			return nil, err
		}
		cancelled, err := store.CancelBotOffer(bot.ID, actor.Account.ID)
		if err != nil {
			return nil, errStorageUnavailable
		}
		if cancelled && bot.Offer != nil {
			s.audit(actor, botHandover, bot.Username, "to: "+bot.Offer.Username, "cancelled")
		}
		return nil, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "release-bot", Method: http.MethodDelete, Path: "/api/v1/bots/{botId}/owner", DefaultStatus: http.StatusNoContent, Summary: "Stop managing a bot",
		Description: "The bot becomes a normal account. It is removed after 90 days without a sign-in unless someone adds it again."},
		func(ctx context.Context, in *struct {
			BotID string `path:"botId" maxLength:"100"`
		}) (*struct{}, error) {
			actor, bot, err := s.ownedBot(ctx, in.BotID)
			if err != nil {
				return nil, err
			}
			if _, err = store.UnlinkBot(bot.ID); err != nil {
				return nil, errStorageUnavailable
			}
			s.audit(actor, botUnlink, bot.Username, "owner: "+actor.Account.Username, "released")
			s.releaseBot(bot.ID)
			return nil, nil
		})
	huma.Register(s.API, huma.Operation{OperationID: "delete-bot", Method: http.MethodDelete, Path: "/api/v1/bots/{botId}", DefaultStatus: http.StatusNoContent, MaxBodyBytes: 4096, Summary: "Delete a bot you manage",
		Description: "Needs your own password, or a passkey confirmation in its place. Final: the bot's account is removed, on the associated IRC server too, and its name can never be registered again."},
		func(ctx context.Context, in *struct {
			BotID string `path:"botId" maxLength:"100"`
			Body  BotDeletion
		}) (*struct{}, error) {
			actor, bot, err := s.ownedBot(ctx, in.BotID)
			if err != nil {
				return nil, err
			}
			if err = s.options.Auth.DeleteBot(actor, bot, auth.PasskeyProof{Password: in.Body.Password, Confirmation: in.Body.Confirmation}); err != nil {
				outcome := "failed"
				if proofRefused(err) {
					outcome = "refused"
				}
				s.audit(actor, "bot-delete", bot.Username, "", outcome)
				return nil, authError(err)
			}
			s.audit(actor, "bot-delete", bot.Username, "", "deleted")
			s.Manager.SetManagedBot(bot.ID, false)
			return nil, nil
		})
	huma.Register(s.API, huma.Operation{OperationID: "list-bot-offers", Method: http.MethodGet, Path: "/api/v1/bot-offers", Summary: "List the bots offered to you"}, func(ctx context.Context, _ *struct{}) (*Output[Items[BotOfferView]], error) {
		bots, err := store.BotOffersFor(ctx, principal(ctx).Account.ID)
		if err != nil {
			return nil, errStorageUnavailable
		}
		out := make([]BotOfferView, 0, len(bots))
		for _, bot := range bots {
			if bot.Offer == nil {
				continue
			}
			_, _, profile := s.botProfile(bot.ID)
			out = append(out, BotOfferView{BotID: bot.ID, Username: bot.Username, From: bot.Owner.Username, OfferedAt: bot.Offer.OfferedAt, ExpiresAt: bot.Offer.ExpiresAt, Profile: profile})
		}
		return result(Items[BotOfferView]{out}, nil)
	})
	huma.Register(s.API, huma.Operation{OperationID: "accept-bot-offer", Method: http.MethodPost, Path: "/api/v1/bot-offers/{botId}/accept", Summary: "Accept a bot offered to you",
		Description: "You become the bot's owner at once and the former owner loses all access. Set a new password for the bot: the former owner may know the current one."},
		func(ctx context.Context, in *struct {
			BotID string `path:"botId" maxLength:"100"`
		}) (*Output[BotAccount], error) {
			actor := principal(ctx)
			offered, err := s.offeredBot(ctx, actor, in.BotID)
			if err != nil {
				return nil, err
			}
			former, err := store.AcceptBotOffer(offered.ID, actor.Account.ID)
			if errors.Is(err, storage.ErrNotFound) {
				return nil, huma.Error404NotFound("That offer doesn’t exist any more.")
			}
			if err != nil {
				s.audit(actor, botHandover, offered.Username, "from: "+offered.Owner.Username, "refused: rule")
				return nil, botError(err)
			}
			s.audit(actor, botHandover, offered.Username, "from: "+former, "accepted")
			bot, err := store.Bot(ctx, offered.ID)
			if err != nil {
				return nil, errStorageUnavailable
			}
			return result(s.botView(bot), nil)
		})
	huma.Register(s.API, huma.Operation{OperationID: "decline-bot-offer", Method: http.MethodDelete, Path: "/api/v1/bot-offers/{botId}", DefaultStatus: http.StatusNoContent, Summary: "Decline a bot offered to you"}, func(ctx context.Context, in *struct {
		BotID string `path:"botId" maxLength:"100"`
	}) (*struct{}, error) {
		actor := principal(ctx)
		offered, err := s.offeredBot(ctx, actor, in.BotID)
		if err != nil {
			return nil, err
		}
		if _, err = store.DeclineBotOffer(offered.ID, actor.Account.ID); err != nil {
			return nil, errStorageUnavailable
		}
		s.audit(actor, botHandover, offered.Username, "from: "+offered.Owner.Username, "declined")
		return nil, nil
	})
	huma.Register(s.API, huma.Operation{OperationID: "administration-bots", Method: http.MethodGet, Path: administrationPrefix + "/bots", Summary: "List every managed bot for owners"}, func(ctx context.Context, _ *struct{}) (*Output[Items[BotAccount]], error) {
		if _, err := s.requireOwner(ctx); err != nil {
			return nil, err
		}
		bots, err := store.Bots(ctx, 500)
		if err != nil {
			return nil, errStorageUnavailable
		}
		out := make([]BotAccount, 0, len(bots))
		for _, bot := range bots {
			out = append(out, s.botView(bot))
		}
		return result(Items[BotAccount]{out}, nil)
	})
	huma.Register(s.API, huma.Operation{OperationID: "administration-assign-bot-owner", Method: http.MethodPost, Path: administrationPrefix + "/bots", MaxBodyBytes: 4096, Summary: "Assign or change the owner of a bot",
		Description: "The account becomes a managed bot of the owner at once, without its password and without the owner accepting. A former owner loses all access, and a pending offer ends. Refused with 409 for an account that is not yet a bot and has a valid sign-in or a passkey: a person uses it."},
		func(ctx context.Context, in *struct{ Body BotAssignment }) (*Output[BotAccount], error) {
			return s.assignBotOwner(ctx, in.Body)
		})
	huma.Register(s.API, huma.Operation{OperationID: "administration-remove-bot-owner", Method: http.MethodDelete, Path: administrationPrefix + "/bots/{botId}/owner", DefaultStatus: http.StatusNoContent, Summary: "Remove the owner of a bot"}, func(ctx context.Context, in *struct {
		BotID  string `path:"botId" maxLength:"100"`
		Reason string `query:"reason" maxLength:"500"`
	}) (*struct{}, error) {
		actor, err := s.requireOwner(ctx)
		if err != nil {
			return nil, err
		}
		bot, err := store.Bot(ctx, in.BotID)
		if errors.Is(err, storage.ErrNotFound) {
			return nil, huma.Error404NotFound("That bot doesn’t exist.")
		}
		if err != nil {
			return nil, errStorageUnavailable
		}
		if _, err = store.UnlinkBot(bot.ID); err != nil {
			return nil, errStorageUnavailable
		}
		reason := "owner: " + bot.Owner.Username
		if given := strings.TrimSpace(in.Reason); given != "" {
			reason += "; " + given
		}
		s.audit(actor, botUnlink, bot.Username, reason, "removed")
		s.releaseBot(bot.ID)
		return nil, nil
	})
	if s.options.Files != nil {
		s.registerBotUploads(router)
	}
}

// registerBotUploads lets an owner upload a banner or background that the bot account owns, so
// the file's clean-up and quota rules apply unchanged.
func (s *Server) registerBotUploads(router chi.Router) {
	router.Post("/api/v1/bots/{botId}/uploads", func(w http.ResponseWriter, r *http.Request) {
		_, bot, err := s.ownedBot(r.Context(), chi.URLParam(r, "botId"))
		if err != nil {
			status := http.StatusNotFound
			detail := "That bot doesn’t exist."
			if errors.Is(err, errStorageUnavailable) {
				status, detail = http.StatusServiceUnavailable, "account storage is unavailable"
			}
			writeProblem(w, detail, status)
			return
		}
		s.upload(w, r.WithContext(asBot(r.Context(), bot.ID)))
	})
	s.API.OpenAPI().AddOperation(&huma.Operation{OperationID: "upload-bot-file", Method: "POST", Path: "/api/v1/bots/{botId}/uploads", Summary: "Upload a file that a bot you manage owns",
		Description: "Requires the session cookie. The file belongs to the bot account, as for a profile picture or a profile banner, and stays on this server. Optional networkId selects the bot's connection to the associated IRC server. Files are bounded and MIME-sniffed by the streaming handler.",
		Parameters: []*huma.Param{
			{Name: "botId", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "networkId", In: "query", Schema: &huma.Schema{Type: "string"}},
		},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"multipart/form-data": {Schema: &huma.Schema{Type: "object", Required: []string{"file"}, Properties: map[string]*huma.Schema{"file": {Type: "string", Format: "binary"}}}}}},
		Responses:   map[string]*huma.Response{"201": {Description: "Uploaded file metadata", Content: map[string]*huma.MediaType{"application/json": {Schema: s.API.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(filehost.Upload{}), true, "Upload")}}}}})
}

// offeredBot finds the bot that was offered to actor, or answers 404.
func (s *Server) offeredBot(ctx context.Context, actor auth.Principal, botID string) (storage.Bot, error) {
	bots, err := s.options.Store.BotOffersFor(ctx, actor.Account.ID)
	if err != nil {
		return storage.Bot{}, errStorageUnavailable
	}
	for _, bot := range bots {
		if bot.ID == botID {
			return bot, nil
		}
	}
	return storage.Bot{}, huma.Error404NotFound("That offer doesn’t exist any more.")
}

func (s *Server) linkBot(ctx context.Context, in auth.BotLink) (*Output[BotAccount], error) {
	store := s.options.Store
	actor := principal(ctx)
	name := strings.TrimSpace(in.Username)
	if managed, err := store.IsManagedBot(actor.Account.ID); err != nil {
		return nil, errStorageUnavailable
	} else if managed {
		s.audit(actor, botAction, name, "", "refused: bot")
		return nil, huma.Error403Forbidden("A bot can’t manage other bots.")
	}
	owned, err := store.BotsOf(ctx, actor.Account.ID)
	if err != nil {
		return nil, errStorageUnavailable
	}
	if len(owned) >= storage.MaxBotsPerOwner {
		s.audit(actor, botAction, name, "", "refused: limit")
		return nil, botError(storage.ErrBotLimit)
	}
	account, created, err := s.options.Auth.ClaimBot(ctx, actor, in, s.mayCreateBots(actor.Account.ID))
	if err != nil {
		outcome := "failed"
		var invalid auth.InvalidError
		if errors.Is(err, auth.ErrBotProof) || errors.Is(err, auth.ErrBotCreation) || errors.Is(err, auth.ErrLimited) || errors.As(err, &invalid) {
			outcome = "refused"
		}
		s.audit(actor, botAction, name, "", outcome)
		return nil, botError(err)
	}
	linked, err := store.LinkBotOwner(account.ID, actor.Account.ID, storage.BotOwnerFromPassword, actor.Account.Username)
	if err != nil {
		outcome := "refused: rule"
		if errors.Is(err, storage.ErrBotHasOwner) {
			outcome = "refused: has owner"
		}
		s.audit(actor, botAction, account.Username, "", outcome)
		return nil, botError(err)
	}
	s.keepBotOn(account.ID)
	outcome := "already linked"
	switch {
	case created:
		outcome = "created"
	case linked:
		outcome = "linked"
	}
	s.audit(actor, botAction, account.Username, "", outcome)
	bot, err := store.Bot(ctx, account.ID)
	if err != nil {
		return nil, errStorageUnavailable
	}
	return result(s.botView(bot), nil)
}

// keepBotOn makes a bot's connection to the associated IRC server stay on while it has an owner.
func (s *Server) keepBotOn(botID string) {
	s.Manager.SetManagedBot(botID, true)
	if err := s.Manager.SignIn(botID); err != nil {
		slog.Warn("Connecting a managed bot failed", "bot", botID, "error", err)
	}
	// SignIn brings back only networks that a sign-out turned off. A home network the account
	// disconnected itself, or that was skipped while the connection pool was full, needs this.
	if home := s.Manager.HomeNetworkID(); home != "" {
		if network, err := s.Manager.Network(botID, home); err == nil && network.Status == "disconnected" {
			if err = s.Manager.Reconnect(botID, home); err != nil {
				slog.Warn("Connecting a managed bot failed", "bot", botID, "error", err)
			}
		}
	}
}

func (s *Server) offerBot(ctx context.Context, botID string, in BotHandover) (*Output[BotAccount], error) {
	store := s.options.Store
	actor, bot, err := s.ownedBot(ctx, botID)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Username)
	if err = s.options.Auth.Prove(actor, in.Current, in.Confirmation, auth.ConfirmActionBotHandover); err != nil {
		if proofRefused(err) {
			s.audit(actor, botHandover, bot.Username, "to: "+name, "refused")
		}
		return nil, authError(err)
	}
	target, _, err := store.AccountByUsername(name)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, huma.Error404NotFound("No account has that username.")
	}
	if err != nil {
		return nil, errStorageUnavailable
	}
	if target.ID == actor.Account.ID {
		return nil, huma.Error422UnprocessableEntity("You already manage this bot.")
	}
	if target.ID == bot.ID {
		return nil, huma.Error422UnprocessableEntity("A bot can’t manage itself.")
	}
	if err = store.OfferBot(bot.ID, actor.Account.ID, target.ID); err != nil {
		s.audit(actor, botHandover, bot.Username, "to: "+target.Username, "refused: rule")
		return nil, botError(err)
	}
	s.audit(actor, botHandover, bot.Username, "to: "+target.Username, "offered")
	offered, err := store.Bot(ctx, bot.ID)
	if err != nil {
		return nil, errStorageUnavailable
	}
	return result(s.botView(offered), nil)
}

func (s *Server) assignBotOwner(ctx context.Context, in BotAssignment) (*Output[BotAccount], error) {
	store := s.options.Store
	actor, err := s.requireOwner(ctx)
	if err != nil {
		return nil, err
	}
	botName, ownerName := strings.TrimSpace(in.Bot), strings.TrimSpace(in.Owner)
	bot, _, err := store.AccountByUsername(botName)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, huma.Error404NotFound("No account here has that username. Add a bot that only has an account on the IRC server with its password, in Settings.")
	}
	if err != nil {
		return nil, errStorageUnavailable
	}
	owner, _, err := store.AccountByUsername(ownerName)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, huma.Error404NotFound("No account has the owner’s username.")
	}
	if err != nil {
		return nil, errStorageUnavailable
	}
	if bot.ID == owner.ID {
		return nil, huma.Error422UnprocessableEntity("A bot can’t manage itself.")
	}
	managed, err := store.IsManagedBot(bot.ID)
	if err != nil {
		return nil, errStorageUnavailable
	}
	if !managed {
		// A person uses an account that is signed in or has a passkey. They can add it as a
		// bot themselves, with its password.
		user, err := store.AdminUser(ctx, bot.ID)
		if err != nil {
			return nil, errStorageUnavailable
		}
		keys, err := store.Passkeys(bot.ID)
		if err != nil {
			return nil, errStorageUnavailable
		}
		if user.Sessions > 0 || len(keys) > 0 {
			s.audit(actor, botAssignAction, bot.Username, "owner: "+owner.Username, "refused: in use")
			return nil, huma.Error409Conflict("Someone uses this account: it is signed in or has a passkey. They can add it as a bot themselves, with its password.")
		}
	}
	former, err := store.AssignBotOwner(bot.ID, owner.ID, actor.Account.Username)
	if err != nil {
		s.audit(actor, botAssignAction, bot.Username, "owner: "+owner.Username, "refused: rule")
		return nil, botError(err)
	}
	s.keepBotOn(bot.ID)
	reason := []string{"owner: " + owner.Username}
	if former != "" {
		reason = append(reason, "was: "+former)
	}
	if given := strings.TrimSpace(in.Reason); given != "" {
		reason = append(reason, given)
	}
	outcome := "assigned"
	if managed && former == "" {
		// AssignBotOwner answers with no former owner when the owner didn't change.
		outcome = "already assigned"
	}
	s.audit(actor, botAssignAction, bot.Username, strings.Join(reason, "; "), outcome)
	assigned, err := store.Bot(ctx, bot.ID)
	if err != nil {
		return nil, errStorageUnavailable
	}
	return result(s.botView(assigned), nil)
}
