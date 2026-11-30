package api

import (
	"encoding/json"
	"github.com/danielgtaylor/huma/v2"
	"ircord/backend/internal/storage"
	"reflect"
)

type Output[T any] struct{ Body T }

func empty(err error) (*struct{}, error) { return nil, commandFailure(err) }

type Items[T any] struct {
	Items []T `json:"items" nullable:"false"`
}

func (p Items[T]) MarshalJSON() ([]byte, error) {
	type wire Items[T]
	if p.Items == nil {
		p.Items = []T{}
	}
	return json.Marshal(wire(p))
}

// AccountDeletion confirms deleting the signed-in account.
type AccountDeletion struct {
	Password     string `json:"password,omitempty" maxLength:"256" writeOnly:"true" doc:"The current password. Needed unless confirmation is given."`
	Confirmation string `json:"confirmation,omitempty" maxLength:"64" writeOnly:"true" doc:"A passkey confirmation from POST /api/v1/auth/passkeys/confirmation, or one a desktop app collected from a browser for the delete-account action, in place of the password."`
}
type AccountSession struct {
	Account *storage.Account `json:"account"`
}

func (AccountSession) Schema(reg huma.Registry) *huma.Schema {
	return &huma.Schema{Type: "object", AdditionalProperties: false, Required: []string{"account"}, Properties: map[string]*huma.Schema{"account": {AnyOf: []*huma.Schema{reg.Schema(reflect.TypeOf(storage.Account{}), true, "Account"), {Type: "null"}}}}}
}

type PushKey struct {
	PublicKey string `json:"publicKey"`
	Enabled   bool   `json:"enabled"`
}
