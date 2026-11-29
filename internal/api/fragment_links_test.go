package api_test

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"github.com/teagramhq/teagram-server/internal/fragmentlink"
)

func decodeGeneratedFragmentLink(t *testing.T, link string) fragmentlink.Link {
	t.Helper()
	marker := strings.LastIndex(link, "#")
	if marker < 0 {
		t.Fatalf("generated link %q has no fragment", link)
	}
	target, err := fragmentlink.Decode(link[marker:])
	if err != nil {
		t.Fatalf("decode generated link %q: %v", link, err)
	}
	return target
}

func assertGeneratedFragmentLink(t *testing.T, link, prefix string, want fragmentlink.Link) {
	t.Helper()
	if !strings.HasPrefix(link, prefix+"#~") {
		t.Fatalf("generated link = %q, want %q#~ fragment", link, prefix)
	}
	got := decodeGeneratedFragmentLink(t, link)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generated link target = %#v, want %#v", got, want)
	}
}

func v1JoinLinkForTest(t *testing.T, prefix, hash string) string {
	t.Helper()
	rawHash, err := base64.RawURLEncoding.DecodeString(hash)
	if err != nil {
		t.Fatalf("decode channel invite hash: %v", err)
	}
	code, err := fragmentlink.Encode(fragmentlink.Link{Type: fragmentlink.TypeJoinChat, Hash: rawHash})
	if err != nil {
		t.Fatalf("encode v1 channel invite link: %v", err)
	}
	return prefix + code
}
