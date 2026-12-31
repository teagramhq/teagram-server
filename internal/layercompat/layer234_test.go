package layercompat_test

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// addLayer235Fields sets the field layer 235 added to userFull.
func addLayer235Fields(object bin.Encoder) {
	if full, ok := object.(*tg.UsersUserFull); ok {
		full.FullUser.BotProfileWidget = tg.BotProfileWidget{
			CanQuery:        true,
			BackgroundQuery: true,
			Payload:         []byte("widget"),
			PublicData:      "public",
			PublicDataHash:  235,
			ChatData:        "chat",
		}
	}
}

// layer234Golden reads an object as encoded by gotd v0.168.0, a layer-234
// release, from the fixtures with their layer-234 fields set.
func layer234Golden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "layer234", name+".hex"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	return decoded
}

func settledLayer235Fixture(t *testing.T, i int) bin.Encoder {
	t.Helper()
	object := settledFixture(t, i)
	addLayer235Fields(object)
	if err := object.Encode(&bin.Buffer{}); err != nil {
		t.Fatalf("encode source: %v", err)
	}
	return object
}

// Every older form is checked with all newer optional fields set.
func TestForLayerDropsLayer235FieldsFromOlderForms(t *testing.T) {
	for i, fixture := range layer233Fixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			source := settledLayer235Fixture(t, i)
			for _, tier := range []struct {
				layer int64
				want  []byte
			}{
				{layer: 232, want: layer233Golden(t, fixture.name)},
				{layer: 233, want: layer233Golden(t, fixture.name)},
				{layer: 234, want: layer234Golden(t, fixture.name)},
			} {
				if got := encodeForTest(t, source, tier.layer, true); !bytes.Equal(got, tier.want) {
					t.Errorf("layer %d\n got %x\nwant %x", tier.layer, got, tier.want)
				}
			}
			if !reflect.DeepEqual(source, settledLayer235Fixture(t, i)) {
				t.Error("older-layer encoding changed the source object")
			}
		})
	}
}

func TestForLayerUserFullConstructorByLayer(t *testing.T) {
	full := &tg.UsersUserFull{FullUser: tg.UserFull{ID: 7, About: "about"}}
	addLayer235Fields(full)
	for _, test := range []struct {
		layer int64
		known bool
		want  uint32
	}{
		{layer: 228, known: true, want: 0x06cbe645},
		{layer: 231, known: true, want: 0x06cbe645},
		{layer: 232, known: true, want: 0xb90c2afd},
		{layer: 233, known: true, want: 0xb90c2afd},
		{layer: 234, known: true, want: 0xb90c2afd},
		{layer: 235, known: true, want: 0x12c774ad},
		{layer: 236, known: true, want: 0x12c774ad},
		{layer: 237, known: true, want: 0x12c774ad},
		{layer: 10000, known: true, want: 0x12c774ad},
		{known: false, want: 0x12c774ad},
	} {
		if got := idAt(encodeForTest(t, full, test.layer, test.known), 4); got != test.want {
			t.Errorf("userFull at layer %d (known %t) = %#08x, want %#08x", test.layer, test.known, got, test.want)
		}
	}
}
