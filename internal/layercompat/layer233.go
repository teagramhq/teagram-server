package layercompat

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// Layer 234 changed nine constructors the server emits. Their layer-233 forms
// are built here from a copy with the newer fields unset, so that gotd's own
// encoder writes every field both layers have.

// layer233Form returns the layer-233 form of a constructor that layer 234
// changed, or of one that nests peerSettings, which gotd encodes as a concrete
// field. The object is copied: one result serves every connection of an owner
// and the replay cache.
func layer233Form(object any) (bin.Encoder, bool) {
	switch current := object.(type) {
	case *tg.MessagesDialogs:
		result := *current
		result.Flags, result.Topics = 0, nil
		return &messagesDialogs233{&result}, true
	case *tg.MessagesDialogsSlice:
		result := *current
		result.Flags, result.Topics = 0, nil
		return &messagesDialogsSlice233{&result}, true
	case *tg.MessagesPeerDialogs:
		result := *current
		result.Flags, result.Topics = 0, nil
		return &messagesPeerDialogs233{&result}, true
	case *tg.UpdatesDifference:
		result := *current
		result.Flags, result.Topics = 0, nil
		return &updatesDifference233{&result}, true
	case *tg.UpdatesDifferenceSlice:
		result := *current
		result.Flags, result.Topics = 0, nil
		return &updatesDifferenceSlice233{&result}, true
	case *tg.UpdatesChannelDifference:
		result := *current
		result.Flags.Unset(2)
		result.Topics = nil
		return &updatesChannelDifference233{&result}, true
	case *tg.DraftMessage:
		result := *current
		result.Flags.Unset(10)
		result.AiStyle = tg.InputAiComposeStyle{}
		return &draftMessage233{&result}, true
	case *tg.DraftMessageEmpty:
		result := *current
		result.Flags.Unset(1)
		result.AiStyle = tg.InputAiComposeStyle{}
		return &draftMessageEmpty233{&result}, true
	case *tg.MessagesPeerSettings:
		result := *current
		result.Settings = withoutLayer234PeerSettings(result.Settings)
		return &messagesPeerSettings233{&result}, true
	case *tg.UpdatePeerSettings:
		result := *current
		result.Settings = withoutLayer234PeerSettings(result.Settings)
		return &updatePeerSettings233{&result}, true
	default:
		return nil, false
	}
}

// encodeWithoutFlags writes a constructor whose layer-233 form lacks the
// leading flags word that layer 234 added.
func encodeWithoutFlags(b *bin.Buffer, id uint32, bare func(*bin.Buffer) error) error {
	b.PutID(id)
	start := len(b.Buf)
	if err := bare(b); err != nil {
		return fmt.Errorf("encode layer 233 constructor %#08x: %w", id, err)
	}
	if len(b.Buf) < start+4 || binary.LittleEndian.Uint32(b.Buf[start:]) != 0 {
		return fmt.Errorf("encode layer 233 constructor %#08x: flags word is not empty", id)
	}
	b.Buf = append(b.Buf[:start], b.Buf[start+4:]...)
	return nil
}

type messagesDialogs233 struct{ *tg.MessagesDialogs }

func (*messagesDialogs233) TypeID() uint32 { return 0x15ba6c40 }

func (d *messagesDialogs233) Encode(b *bin.Buffer) error {
	return encodeWithoutFlags(b, d.TypeID(), d.EncodeBare)
}

type messagesDialogsSlice233 struct{ *tg.MessagesDialogsSlice }

func (*messagesDialogsSlice233) TypeID() uint32 { return 0x71e094f3 }

func (d *messagesDialogsSlice233) Encode(b *bin.Buffer) error {
	return encodeWithoutFlags(b, d.TypeID(), d.EncodeBare)
}

type messagesPeerDialogs233 struct{ *tg.MessagesPeerDialogs }

func (*messagesPeerDialogs233) TypeID() uint32 { return 0x3371c354 }

func (d *messagesPeerDialogs233) Encode(b *bin.Buffer) error {
	return encodeWithoutFlags(b, d.TypeID(), d.EncodeBare)
}

type updatesDifference233 struct{ *tg.UpdatesDifference }

func (*updatesDifference233) TypeID() uint32 { return 0x00f49ca0 }

func (d *updatesDifference233) Encode(b *bin.Buffer) error {
	return encodeWithoutFlags(b, d.TypeID(), d.EncodeBare)
}

type updatesDifferenceSlice233 struct{ *tg.UpdatesDifferenceSlice }

func (*updatesDifferenceSlice233) TypeID() uint32 { return 0xa8fb1981 }

func (d *updatesDifferenceSlice233) Encode(b *bin.Buffer) error {
	return encodeWithoutFlags(b, d.TypeID(), d.EncodeBare)
}

type updatesChannelDifference233 struct{ *tg.UpdatesChannelDifference }

func (*updatesChannelDifference233) TypeID() uint32 { return 0x2064674e }

func (d *updatesChannelDifference233) Encode(b *bin.Buffer) error {
	b.PutID(d.TypeID())
	return d.EncodeBare(b)
}

type draftMessage233 struct{ *tg.DraftMessage }

func (*draftMessage233) TypeID() uint32 { return 0x60fe3294 }

func (d *draftMessage233) Encode(b *bin.Buffer) error {
	b.PutID(d.TypeID())
	return d.EncodeBare(b)
}

type draftMessageEmpty233 struct{ *tg.DraftMessageEmpty }

func (*draftMessageEmpty233) TypeID() uint32 { return 0x1b0c841a }

func (d *draftMessageEmpty233) Encode(b *bin.Buffer) error {
	b.PutID(d.TypeID())
	return d.EncodeBare(b)
}

func withoutLayer234PeerSettings(settings tg.PeerSettings) tg.PeerSettings {
	settings.Flags.Unset(19)
	settings.Flags.Unset(20)
	settings.BotInviterID = 0
	settings.BotOwnerID = 0
	return settings
}

// retagPeerSettings gives the peerSettings encoded at offset its layer-233 id.
func retagPeerSettings(b *bin.Buffer, offset int) error {
	if len(b.Buf) < offset+4 || binary.LittleEndian.Uint32(b.Buf[offset:]) != tg.PeerSettingsTypeID {
		return errors.New("encode layer 233 peerSettings: not at the expected offset")
	}
	binary.LittleEndian.PutUint32(b.Buf[offset:], 0xf47741f7)
	return nil
}

type messagesPeerSettings233 struct{ *tg.MessagesPeerSettings }

func (s *messagesPeerSettings233) Encode(b *bin.Buffer) error {
	b.PutID(tg.MessagesPeerSettingsTypeID)
	return s.EncodeBare(b)
}

func (s *messagesPeerSettings233) EncodeBare(b *bin.Buffer) error {
	start := len(b.Buf)
	if err := s.MessagesPeerSettings.EncodeBare(b); err != nil {
		return fmt.Errorf("encode layer 233 messages.peerSettings: %w", err)
	}
	return retagPeerSettings(b, start)
}

type updatePeerSettings233 struct{ *tg.UpdatePeerSettings }

func (u *updatePeerSettings233) Encode(b *bin.Buffer) error {
	b.PutID(tg.UpdatePeerSettingsTypeID)
	return u.EncodeBare(b)
}

func (u *updatePeerSettings233) EncodeBare(b *bin.Buffer) error {
	start := len(b.Buf)
	if err := u.UpdatePeerSettings.EncodeBare(b); err != nil {
		return fmt.Errorf("encode layer 233 updatePeerSettings: %w", err)
	}
	// The settings follow the peer, which EncodeBare has checked is set.
	var peer bin.Buffer
	if err := u.Peer.Encode(&peer); err != nil {
		return fmt.Errorf("encode layer 233 updatePeerSettings peer: %w", err)
	}
	return retagPeerSettings(b, start+peer.Len())
}

// encodeUserFull writes the body of a userFull with its peerSettings in the
// layer-233 form. full must be the caller's own copy.
func encodeUserFull(b *bin.Buffer, full *tg.UserFull) error {
	full.Settings = withoutLayer234PeerSettings(full.Settings)
	start := len(b.Buf)
	if err := full.EncodeBare(b); err != nil {
		return err
	}
	// userFull starts flags, flags2, id, about:flags.1?string, settings.
	offset := start + 16
	if full.Flags.Has(1) {
		var about bin.Buffer
		about.PutString(full.About)
		offset += about.Len()
	}
	return retagPeerSettings(b, offset)
}

var (
	_ tg.DraftMessageClass = (*draftMessage233)(nil)
	_ tg.DraftMessageClass = (*draftMessageEmpty233)(nil)
	_ tg.UpdateClass       = (*updatePeerSettings233)(nil)
)
