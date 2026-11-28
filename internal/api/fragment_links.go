package api

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/teagramhq/teagram-server/internal/fragmentlink"
)

// fragmentLink builds a bearer link from the operator-configured landing
// origin and server host. Do not derive either value from request Host or
// Origin headers; see the v1 fragment invite threat model in docs/security.md.
func (h *handlers) fragmentLink(target fragmentlink.Link) (string, error) {
	target.Host = h.fragmentLinkHost
	code, err := fragmentlink.Encode(target)
	if err != nil {
		return "", fmt.Errorf("encode v1 fragment link: %w", err)
	}
	return h.cfg.MeURLPrefix + code, nil
}

func (h *handlers) channelInviteFragmentLink(hash string) (string, error) {
	secret, err := base64.RawURLEncoding.DecodeString(hash)
	if err != nil {
		return "", fmt.Errorf("decode channel invite hash: %w", err)
	}
	if base64.RawURLEncoding.EncodeToString(secret) != hash {
		return "", errors.New("channel invite hash is not canonical base64url")
	}
	return h.fragmentLink(fragmentlink.Link{Type: fragmentlink.TypeJoinChat, Hash: secret})
}

func (h *handlers) userInviteFragmentLink(secret string) (string, error) {
	secretBytes, err := hex.DecodeString(secret)
	if err != nil {
		return "", fmt.Errorf("decode user invite secret: %w", err)
	}
	if hex.EncodeToString(secretBytes) != secret {
		return "", errors.New("user invite secret is not canonical lowercase hex")
	}
	return h.fragmentLink(fragmentlink.Link{Type: fragmentlink.TypeSignUpInvite, Secret: secretBytes})
}

func (h *handlers) channelInviteHashFromLink(value string) (string, bool) {
	fragment, ok := fragmentLinkFragment(value)
	if !ok {
		return "", false
	}
	target, err := fragmentlink.Decode(fragment)
	if err != nil || target.Type != fragmentlink.TypeJoinChat || target.Host != h.fragmentLinkHost {
		return "", false
	}
	return base64.RawURLEncoding.EncodeToString(target.Hash), true
}

// fragmentLinkFragment validates a v1 URL's shape, not its landing origin.
// The encoded server host and the revocation handler's channel authorization
// are the relevant checks; the server never fetches the URL.
func fragmentLinkFragment(value string) (string, bool) {
	if strings.HasPrefix(value, "#~") {
		return value, true
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "/" || parsed.RawPath != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment == "" || parsed.RawFragment != "" {
		return "", false
	}
	fragment := "#" + parsed.Fragment
	if !strings.HasPrefix(fragment, "#~") {
		return "", false
	}
	return fragment, true
}
