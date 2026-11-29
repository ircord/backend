package app

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/publicsuffix"
	"ircord/backend/internal/auth"
)

// passkeyPolicy works out where passkeys are bound. The relying-party ID is the host of
// IRCORD_PUBLIC_URL, or the parent domain IRCORD_PASSKEY_RP_ID names; ceremonies are
// accepted from the public origin and the allowed origins under that ID. Passkeys are off,
// with the reason returned, when IRCORD_PASSKEYS is false or the public URL can't carry
// them: an IP address, or plain HTTP anywhere but localhost. A loopback public URL uses
// localhost, so development works at http://localhost:3000.
func passkeyPolicy(publicURL *url.URL, origins []string, get func(string) string) (*auth.PasskeyConfig, string, error) {
	switch strings.ToLower(strings.TrimSpace(get("IRCORD_PASSKEYS"))) {
	case "", "true":
	case "false":
		return nil, "IRCORD_PASSKEYS is false", nil
	default:
		return nil, "", fmt.Errorf("IRCORD_PASSKEYS must be true or false")
	}
	host := strings.ToLower(publicURL.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.IsLoopback() {
			return nil, "the public URL's host is an IP address; passkeys need a domain name", nil
		}
		host = "localhost"
	}
	if publicURL.Scheme != "https" && host != "localhost" {
		return nil, "the public URL doesn't use HTTPS", nil
	}
	rpID := host
	if override := strings.ToLower(strings.TrimSpace(get("IRCORD_PASSKEY_RP_ID"))); override != "" {
		if override != host && (!strings.Contains(override, ".") || !strings.HasSuffix(host, "."+override)) {
			return nil, "", fmt.Errorf("IRCORD_PASSKEY_RP_ID must be the host of IRCORD_PUBLIC_URL (%s) or a parent domain of it", host)
		}
		// Browsers refuse a public suffix such as co.uk as a passkey domain.
		if suffix, _ := publicsuffix.PublicSuffix(override); suffix == override {
			return nil, "", fmt.Errorf("IRCORD_PASSKEY_RP_ID can't be a public suffix such as %s; name a domain registered under it", override)
		}
		rpID = override
	}
	config := &auth.PasskeyConfig{RPID: rpID}
	seen := map[string]bool{}
	for _, raw := range origins {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" {
			continue
		}
		name := strings.ToLower(u.Hostname())
		if name != rpID && !strings.HasSuffix(name, "."+rpID) {
			continue
		}
		if u.Scheme != "https" && (u.Scheme != "http" || name != "localhost") {
			continue
		}
		origin := u.Scheme + "://" + strings.ToLower(u.Host)
		if !seen[origin] {
			seen[origin] = true
			config.Origins = append(config.Origins, origin)
		}
	}
	if len(config.Origins) == 0 {
		return nil, "no allowed origin is under the passkey domain " + rpID, nil
	}
	return config, "", nil
}
