package app

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestPasskeyPolicy(t *testing.T) {
	cases := []struct {
		name, public string
		origins      []string
		env          map[string]string
		rpID         string
		accepted     []string
		off, err     string
	}{
		{name: "same host", public: "https://chat.example.com", origins: []string{"https://chat.example.com", "https://other.example.net"}, rpID: "chat.example.com", accepted: []string{"https://chat.example.com"}},
		{name: "parent domain", public: "https://chat.example.com", origins: []string{"https://example.com", "https://chat.example.com", "https://beta.example.com:8443"}, env: map[string]string{"IRCORD_PASSKEY_RP_ID": "Example.com"}, rpID: "example.com", accepted: []string{"https://example.com", "https://chat.example.com", "https://beta.example.com:8443"}},
		{name: "unrelated domain", public: "https://chat.example.com", env: map[string]string{"IRCORD_PASSKEY_RP_ID": "example.net"}, err: "IRCORD_PASSKEY_RP_ID"},
		{name: "top-level domain", public: "https://chat.example.com", env: map[string]string{"IRCORD_PASSKEY_RP_ID": "com"}, err: "IRCORD_PASSKEY_RP_ID"},
		{name: "public suffix", public: "https://chat.example.co.uk", env: map[string]string{"IRCORD_PASSKEY_RP_ID": "co.uk"}, err: "public suffix"},
		{name: "parent under a public suffix", public: "https://chat.example.co.uk", origins: []string{"https://chat.example.co.uk"}, env: map[string]string{"IRCORD_PASSKEY_RP_ID": "example.co.uk"}, rpID: "example.co.uk", accepted: []string{"https://chat.example.co.uk"}},
		{name: "suffix that isn't a parent", public: "https://chat.myexample.com", env: map[string]string{"IRCORD_PASSKEY_RP_ID": "example.com"}, err: "IRCORD_PASSKEY_RP_ID"},
		{name: "local development", public: "http://127.0.0.1:3000", origins: []string{"http://localhost:3000", "http://127.0.0.1:3000", "http://127.0.0.1:3000"}, rpID: "localhost", accepted: []string{"http://localhost:3000"}},
		{name: "IP address", public: "https://192.0.2.10", origins: []string{"https://192.0.2.10"}, off: "IP address"},
		{name: "plain HTTP", public: "http://chat.example.com", origins: []string{"http://chat.example.com"}, off: "HTTPS"},
		{name: "switched off", public: "https://chat.example.com", origins: []string{"https://chat.example.com"}, env: map[string]string{"IRCORD_PASSKEYS": "false"}, off: "IRCORD_PASSKEYS"},
		{name: "bad switch", public: "https://chat.example.com", env: map[string]string{"IRCORD_PASSKEYS": "maybe"}, err: "IRCORD_PASSKEYS"},
		{name: "plain HTTP origin under the domain", public: "https://chat.example.com", origins: []string{"http://chat.example.com"}, off: "no allowed origin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			public, err := url.Parse(c.public)
			if err != nil {
				t.Fatal(err)
			}
			config, off, err := passkeyPolicy(public, c.origins, func(name string) string { return c.env[name] })
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got error %v, want one about %s", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.off != "" {
				if config != nil || !strings.Contains(off, c.off) {
					t.Fatalf("got %+v, %q; want passkeys off because of %s", config, off, c.off)
				}
				return
			}
			if config == nil || config.RPID != c.rpID || !reflect.DeepEqual(config.Origins, c.accepted) {
				t.Fatalf("got %+v (%s), want %s with %v", config, off, c.rpID, c.accepted)
			}
		})
	}
}
