package api

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/irc"
)

type LinkListInput struct {
	Conversation []string  `query:"conversation,explode" maxItems:"50" doc:"Keep links posted in these channels (conversation IDs; repeat the parameter for several)"`
	Network      string    `query:"network" maxLength:"200" doc:"Keep links posted on this network"`
	Q            string    `query:"q" maxLength:"200" doc:"Keep links whose URL or message text contains this, ignoring ASCII letter case"`
	Host         string    `query:"host" maxLength:"253" doc:"Keep links to this host or its subdomains, such as example.com"`
	Kind         []string  `query:"kind,explode" maxItems:"6" enum:"link,image,gif,video,audio,youtube" doc:"Keep links of these kinds (repeat the parameter for several)"`
	Since        time.Time `query:"since" doc:"Keep links posted at or after this time"`
	Until        time.Time `query:"until" doc:"Keep links posted before this time"`
	Cursor       string    `query:"cursor" maxLength:"4096"`
	Limit        int       `query:"limit" default:"30" minimum:"1" maximum:"50"`
	ContentSelectionInput
}

// ContentSelectionInput is the selection of server-wide views, shared by the
// link catalog and search. Without these parameters a listing keeps every
// conversation, as before.
type ContentSelectionInput struct {
	Scope      string   `query:"scope" enum:"all,server" doc:"all (default) keeps every conversation; server keeps only channels that take part in your server-wide views (see inServerViews)"`
	ChannelTag []string `query:"channelTag,explode" maxItems:"8" doc:"Keep your joined channels that have one of these channel tags (repeat the parameter for several). An unknown tag rejects the request with 422."`
	Sensitive  string   `query:"sensitive" enum:"include,exclude" doc:"exclude drops channels marked NSFW and channels whose classification is unknown. Defaults to exclude with scope=server and to include otherwise."`
}

func (in ContentSelectionInput) selection() irc.ContentSelection {
	return irc.ContentSelection{Scope: in.Scope, ChannelTags: in.ChannelTag, Sensitive: in.Sensitive}
}

// The link catalog is derived from each account's own stored history, so every
// card, count and source is one the account can already read in its channels.
func (s *Server) registerLinks() {
	huma.Register(s.API, huma.Operation{OperationID: "list-links", Method: "GET", Path: "/api/v1/links", Summary: "List links posted in your channels", Description: "Links from your channels' stored history, grouped by resource and ordered by their most recent post. Links in code, deleted messages, ignored senders and closed conversations are left out. Nothing is fetched to build the list."}, func(ctx context.Context, in *LinkListInput) (*Output[irc.LinkPage], error) {
		return result(s.Manager.Links(owner(ctx), irc.LinkQuery{Conversations: in.Conversation, Network: in.Network, Query: in.Q, Host: in.Host, Kinds: in.Kind, Since: in.Since, Until: in.Until, Cursor: in.Cursor, Limit: in.Limit, Selection: in.selection()}))
	})
	huma.Register(s.API, huma.Operation{OperationID: "list-channel-tags", Method: "GET", Path: "/api/v1/channel-tags", Summary: "List channel tags", Description: "The server's channel tag list. Channel operators choose their channel's tags from it. For each tag, lists your joined channels that have it, for building tag filters and counts."}, func(ctx context.Context, _ *struct{}) (*Output[ChannelTagList], error) {
		tags, err := s.Manager.ChannelTags(owner(ctx))
		return result(ChannelTagList{Tags: tags}, err)
	})
}

type ChannelTagList struct {
	Tags []irc.ChannelTagUse `json:"tags" nullable:"false"`
}
