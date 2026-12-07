package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/admin"
	"ircord/backend/internal/channeltag"
	"ircord/backend/internal/storage"
)

// Server owners add, rename and remove channel tags beside the built-in news
// and gallery tags. Owner tags only filter; channel operators then choose them
// for their channels like the built-in ones. The operator can make the same
// changes with the admin bearer token, under the admin prefix.

// AdminChannelTag is one tag of the server's tag list as server owners see it.
type AdminChannelTag struct {
	ID       string `json:"id" pattern:"^[a-z0-9][a-z0-9-]{0,23}$" doc:"Stable tag ID. Channel settings, filters and stored views use it."`
	Name     string `json:"name,omitempty" maxLength:"32" doc:"The name an owner gave the tag. Built-in tags have none; clients translate them by ID."`
	BuiltIn  bool   `json:"builtIn" doc:"The tag ships with IRCord. Owners can't rename or remove it."`
	Channels int    `json:"channels" minimum:"0" doc:"How many channels on this server carry the tag."`
}

// AdminChannelTags is the server's tag list: the built-in tags, then the owner
// tags in the order they were added.
type AdminChannelTags struct {
	Tags     []AdminChannelTag `json:"tags" nullable:"false"`
	MaxOwner int               `json:"maxOwnerTags" doc:"How many tags owners can add."`
}

// AdminChannelTagCreate adds an owner tag.
type AdminChannelTagCreate struct {
	ID   string `json:"id" minLength:"1" maxLength:"24" pattern:"^[a-z0-9][a-z0-9-]{0,23}$" doc:"Lowercase letters, digits and hyphens, starting with a letter or digit. The IDs nsfw, sfw, all, none and those that start with nsfw- are reserved. The ID can't change later."`
	Name string `json:"name" minLength:"1" maxLength:"32" doc:"The name people see: visible characters, unique among owner tags ignoring case, and not news, gallery, nsfw, sfw, all or none."`
}

// AdminChannelTagRename gives an owner tag a new name.
type AdminChannelTagRename struct {
	Name string `json:"name" minLength:"1" maxLength:"32" doc:"The name people see: visible characters, unique among owner tags ignoring case, and not news, gallery, nsfw, sfw, all or none."`
}

type adminChannelTagPath struct {
	ID string `path:"id" minLength:"1" maxLength:"24" doc:"The tag ID."`
}

// channelTagEditor is whoever changes the tag list: the name saved with the
// list, and the audit log that records each change.
type channelTagEditor struct {
	by    string
	audit func(action, id, outcome string)
}

// ownerTagEditor returns the signed-in server owner as the editor. Owner
// changes go to the owner audit log under the owner's username.
func (s *Server) ownerTagEditor(ctx context.Context) (channelTagEditor, error) {
	actor, err := s.requireOwner(ctx)
	if err != nil {
		return channelTagEditor{}, err
	}
	return channelTagEditor{by: actor.Account.Username, audit: func(action, id, outcome string) {
		s.audit(actor, action, id, "", outcome)
	}}, nil
}

// operatorTagEditor returns the admin bearer token as the editor. Like the
// other admin routes, its changes go to the operator audit log, and the list
// is saved as changed by "operator", as the operator's owner grants are.
func (s *Server) operatorTagEditor(context.Context) (channelTagEditor, error) {
	if s.options.Store == nil {
		return channelTagEditor{}, huma.Error501NotImplemented("this backend has no IRCord accounts")
	}
	return channelTagEditor{by: "operator", audit: func(action, id, outcome string) {
		_ = s.options.Store.RecordAdminEvent(action, id, outcome)
	}}, nil
}

func (s *Server) adminChannelTags() (*Output[AdminChannelTags], error) {
	counts, err := s.Manager.ChannelTagCounts()
	if err != nil {
		return nil, huma.Error503ServiceUnavailable("Channel settings are unavailable.")
	}
	out := AdminChannelTags{Tags: []AdminChannelTag{}, MaxOwner: channeltag.MaxOwnerTags}
	for _, tag := range channeltag.List() {
		out.Tags = append(out.Tags, AdminChannelTag{ID: tag.ID, Name: tag.Name, BuiltIn: tag.BuiltIn, Channels: counts[tag.ID]})
	}
	return result(out, nil)
}

// channelTagError audits a tag change that did not happen and turns it into a
// response. A broken rule is "refused"; a storage failure is "failed", as for
// other owner actions.
func channelTagError(editor channelTagEditor, action, id string, err error) error {
	var invalid channeltag.Invalid
	outcome, response := "refused", error(nil)
	switch {
	case errors.As(err, &invalid):
		response = huma.Error422UnprocessableEntity(invalid.Error())
	case errors.Is(err, channeltag.ErrExists):
		response = problem(http.StatusConflict, "This server already has a tag with this ID.", problemResourceConflict)
	case errors.Is(err, channeltag.ErrBuiltIn):
		response = problem(http.StatusConflict, "Built-in tags can't be renamed or removed.", problemResourceConflict)
	case errors.Is(err, channeltag.ErrUnknown):
		response = huma.Error404NotFound("This server has no owner tag with this ID.")
	default:
		outcome, response = "failed", huma.Error503ServiceUnavailable("The tag list couldn't be saved.")
	}
	editor.audit(action, id, outcome)
	return response
}

func (s *Server) registerChannelTagAdministration() {
	s.registerChannelTagRoutes(administrationPrefix+"/channel-tags", "administration", s.ownerTagEditor)
	s.registerChannelTagRoutes(admin.Prefix+"/channel-tags", "admin", s.operatorTagEditor)
}

// registerChannelTagRoutes registers the tag list routes under path. Owners
// and the operator share them; editor checks access and names who changes the
// list. The OpenAPI document gives each path its security scheme.
func (s *Server) registerChannelTagRoutes(path, operationPrefix string, editor func(context.Context) (channelTagEditor, error)) {
	huma.Register(s.API, huma.Operation{OperationID: operationPrefix + "-channel-tags", Method: http.MethodGet, Path: path, Summary: "The server's channel tag list, with how many channels use each tag"}, func(ctx context.Context, _ *struct{}) (*Output[AdminChannelTags], error) {
		if _, err := editor(ctx); err != nil {
			return nil, err
		}
		return s.adminChannelTags()
	})
	huma.Register(s.API, huma.Operation{OperationID: operationPrefix + "-create-channel-tag", Method: http.MethodPost, Path: path, DefaultStatus: http.StatusCreated, Summary: "Add a channel tag",
		Description: "Adds a tag that only filters. Channel operators can then choose it for their channels. Refused with 409 when the ID is taken and with 422 when the ID or name breaks a rule or the list is full.", MaxBodyBytes: 4096}, func(ctx context.Context, in *struct{ Body AdminChannelTagCreate }) (*Output[AdminChannelTags], error) {
		e, err := editor(ctx)
		if err != nil {
			return nil, err
		}
		// A channel that an interrupted removal left with this ID must not
		// get the new tag.
		if err = s.Manager.PruneChannelTags(); err != nil {
			e.audit("channel-tag-add", in.Body.ID, "failed")
			return nil, huma.Error503ServiceUnavailable("Channel settings are unavailable.")
		}
		if _, err = channeltag.Add(in.Body.ID, in.Body.Name, s.saveChannelTags(ctx, e.by)); err != nil {
			return nil, channelTagError(e, "channel-tag-add", in.Body.ID, err)
		}
		e.audit("channel-tag-add", in.Body.ID, "added")
		return s.adminChannelTags()
	})
	huma.Register(s.API, huma.Operation{OperationID: operationPrefix + "-rename-channel-tag", Method: http.MethodPatch, Path: path + "/{id}", Summary: "Rename a channel tag",
		Description: "Changes the name people see. The ID, and so each channel's use of the tag, stays the same. Built-in tags can't be renamed.", MaxBodyBytes: 4096}, func(ctx context.Context, in *struct {
		ID   string `path:"id" minLength:"1" maxLength:"24" doc:"The tag ID."`
		Body AdminChannelTagRename
	}) (*Output[AdminChannelTags], error) {
		e, err := editor(ctx)
		if err != nil {
			return nil, err
		}
		if _, err = channeltag.Rename(in.ID, in.Body.Name, s.saveChannelTags(ctx, e.by)); err != nil {
			return nil, channelTagError(e, "channel-tag-rename", in.ID, err)
		}
		e.audit("channel-tag-rename", in.ID, "renamed")
		return s.adminChannelTags()
	})
	huma.Register(s.API, huma.Operation{OperationID: operationPrefix + "-delete-channel-tag", Method: http.MethodDelete, Path: path + "/{id}", Summary: "Remove a channel tag",
		Description: "Takes the tag off the list and off every channel that has it; members receive the changed channel settings. Stored view filters drop the tag when they are next read. Removing an ID that is not on the list changes nothing, so a failed removal can be repeated. Built-in tags can't be removed."}, func(ctx context.Context, in *adminChannelTagPath) (*Output[AdminChannelTags], error) {
		e, err := editor(ctx)
		if err != nil {
			return nil, err
		}
		if _, err = channeltag.Remove(in.ID, s.saveChannelTags(ctx, e.by)); err != nil {
			return nil, channelTagError(e, "channel-tag-remove", in.ID, err)
		}
		if err = s.Manager.PruneChannelTags(); err != nil {
			e.audit("channel-tag-remove", in.ID, "failed: off the list, some channels not yet updated")
			return nil, huma.Error503ServiceUnavailable("The tag is off the list, but some channels still have it. Remove it again to finish.")
		}
		e.audit("channel-tag-remove", in.ID, "removed")
		return s.adminChannelTags()
	})
}

func (s *Server) saveChannelTags(ctx context.Context, by string) func(string) error {
	return func(value string) error {
		return s.options.Store.SaveServerSetting(ctx, storage.SettingChannelTags, value, by)
	}
}
