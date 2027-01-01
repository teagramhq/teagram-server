package layercompat_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// addLayer234Fields sets every field layer 234 added, at any depth.
func addLayer234Fields(value reflect.Value) {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !value.IsNil() {
			addLayer234Fields(value.Elem())
		}
	case reflect.Slice:
		for i := range value.Len() {
			addLayer234Fields(value.Index(i))
		}
	case reflect.Struct:
		for i := range value.NumField() {
			field := value.Field(i)
			switch value.Type().Field(i).Name {
			case "Topics":
				field.Set(reflect.ValueOf([]tg.ForumTopicClass{&tg.ForumTopicDeleted{ID: 77}}))
			case "AiStyle":
				field.Set(reflect.ValueOf(tg.InputAiComposeStyle{Proofread: true, ToLang: "de"}))
			case "BotInviterID", "BotOwnerID":
				field.SetInt(234_000_001)
			default:
				addLayer234Fields(field)
			}
		}
	}
}

func layer233Golden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "layer233", name+".hex"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	return decoded
}

// settledFixture returns fixture i with the layer-234 fields set and encoded
// once, so that gotd's own flag bookkeeping is already applied to it.
func settledFixture(t *testing.T, i int) bin.Encoder {
	t.Helper()
	object := layer233Fixtures()[i].object
	addLayer234Fields(reflect.ValueOf(object))
	if err := object.Encode(&bin.Buffer{}); err != nil {
		t.Fatalf("encode source: %v", err)
	}
	return object
}

func TestForLayerSendsLayer233Forms(t *testing.T) {
	for i, fixture := range layer233Fixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			want := layer233Golden(t, fixture.name)
			source := settledFixture(t, i)
			for _, layer := range []int64{232, 233} {
				if got := encodeForTest(t, source, layer, true); !bytes.Equal(got, want) {
					t.Errorf("layer %d differs from gotd v0.166.1\n got %x\nwant %x", layer, got, want)
				}
			}
			if !reflect.DeepEqual(source, settledFixture(t, i)) {
				t.Error("layer 233 encoding changed the source object")
			}
		})
	}
}

func TestForLayerCombinesLayer231AndLayer233Forms(t *testing.T) {
	// With no newer field set, these forms differ from layer 233 by id alone.
	older := strings.NewReplacer(
		string(binary.LittleEndian.AppendUint32(nil, tg.ChannelTypeID)), "\xc6\x34\x9f\xd4",
		string(binary.LittleEndian.AppendUint32(nil, tg.MessageReplyHeaderTypeID)), "\x66\xdd\x97\x1b",
		"\xfd\x2a\x0c\xb9", "\x45\xe6\xcb\x06",
		string(binary.LittleEndian.AppendUint32(nil, tg.InputReplyToMessageTypeID)), "\xc2\xb7\xd4\x3b",
	)
	for i, fixture := range layer233Fixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			want := []byte(older.Replace(string(layer233Golden(t, fixture.name))))
			source := settledFixture(t, i)
			for _, layer := range []int64{228, 231} {
				if got := encodeForTest(t, source, layer, true); !bytes.Equal(got, want) {
					t.Errorf("layer %d\n got %x\nwant %x", layer, got, want)
				}
			}
			if got := encodeForTest(t, source, 0, false); !bytes.Equal(got, want) {
				t.Errorf("undeclared layer\n got %x\nwant %x", got, want)
			}
			if !reflect.DeepEqual(source, settledFixture(t, i)) {
				t.Error("layer 231 encoding changed the source object")
			}
		})
	}
}

func TestForLayerKeepsCurrentFormsFromLayer235(t *testing.T) {
	constructors := tg.TypesConstructorMap()
	widgets := 0
	for i, fixture := range layer233Fixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			source := settledLayer235Fixture(t, i)
			var want bin.Buffer
			if err := source.Encode(&want); err != nil {
				t.Fatalf("encode source: %v", err)
			}
			for _, layer := range []int64{235, 236, 237, 10000} {
				got := encodeForTest(t, source, layer, true)
				if !bytes.Equal(got, want.Buf) {
					t.Fatalf("layer %d differs from the current encoding", layer)
				}
			}
			decoded := constructors[idAt(want.Buf, 0)]()
			body := &bin.Buffer{Buf: encodeForTest(t, source, 237, true)}
			if err := decoded.Decode(body); err != nil || body.Len() != 0 {
				t.Fatalf("layer 237 decode: %v, %d bytes left", err, body.Len())
			}
			if full, ok := decoded.(*tg.UsersUserFull); ok {
				widgets++
				wantFull := &tg.UsersUserFull{}
				addLayer235Fields(wantFull)
				wantFull.FullUser.BotProfileWidget.SetFlags()
				if got := full.FullUser.BotProfileWidget; !reflect.DeepEqual(got, wantFull.FullUser.BotProfileWidget) {
					t.Errorf("layer 237 bot profile widget = %#v, want %#v", got, wantFull.FullUser.BotProfileWidget)
				}
			}
			if !reflect.DeepEqual(source, settledLayer235Fixture(t, i)) {
				t.Error("current-layer encoding changed the source object")
			}
		})
	}
	if widgets == 0 {
		t.Error("no fixture carried a bot profile widget")
	}
}

func TestForLayerResultConstructorIDs(t *testing.T) {
	for _, test := range []struct {
		object           bin.Encoder
		layer233, latest uint32
	}{
		{object: &tg.MessagesDialogs{}, layer233: 0x15ba6c40, latest: 0x2dfdd993},
		{object: &tg.MessagesDialogsSlice{}, layer233: 0x71e094f3, latest: 0xd1747044},
		{object: &tg.MessagesPeerDialogs{}, layer233: 0x3371c354, latest: 0xa749f3e5},
		{object: &tg.UpdatesDifference{}, layer233: 0x00f49ca0, latest: 0xb78fca40},
		{object: &tg.UpdatesDifferenceSlice{}, layer233: 0xa8fb1981, latest: 0x07c52f53},
		{object: &tg.UpdatesChannelDifference{}, layer233: 0x2064674e, latest: 0xd29de13d},
		{object: &tg.DraftMessage{}, layer233: 0x60fe3294, latest: 0x9cb1d4fa},
		{object: &tg.DraftMessageEmpty{}, layer233: 0x1b0c841a, latest: 0x22c44bc8},
	} {
		if got := idAt(encodeForTest(t, test.object, 233, true), 0); got != test.layer233 {
			t.Errorf("%T at layer 233 = %#08x, want %#08x", test.object, got, test.layer233)
		}
		if got := idAt(encodeForTest(t, test.object, 234, true), 0); got != test.latest {
			t.Errorf("%T at layer 234 = %#08x, want %#08x", test.object, got, test.latest)
		}
	}
	settings := &tg.MessagesPeerSettings{}
	if got := idAt(encodeForTest(t, settings, 233, true), 4); got != 0xf47741f7 {
		t.Errorf("peerSettings at layer 233 = %#08x, want %#08x", got, 0xf47741f7)
	}
	if got := idAt(encodeForTest(t, settings, 234, true), 4); got != 0x2441c84b {
		t.Errorf("peerSettings at layer 234 = %#08x, want %#08x", got, 0x2441c84b)
	}
}
