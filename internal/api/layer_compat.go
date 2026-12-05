package api

import (
	"encoding/binary"
	"io"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

const (
	oldInputReplyToMessageTypeID = 0x3bd4b7c2
	newInputReplyToMessageTypeID = 0x75c1ad70
)

// normalizeLegacyInputReplyTo accepts the previous inputReplyToMessage
// constructor in requests whose generated decoder now expects layer 232+.
// It decodes only request types that contain this field, so matching bytes in
// text, entities, or media payloads are never rewritten.
func normalizeLegacyInputReplyTo(body *bin.Buffer) {
	if body == nil || body.Len() < 4 {
		return
	}
	data := body.Raw()
	constructorOffset, ok := inputReplyToConstructorOffset(data)
	if !ok || constructorOffset < 0 || constructorOffset+4 > len(data) || binary.LittleEndian.Uint32(data[constructorOffset:constructorOffset+4]) != oldInputReplyToMessageTypeID {
		return
	}
	data = append([]byte(nil), data...)
	binary.LittleEndian.PutUint32(data[constructorOffset:constructorOffset+4], newInputReplyToMessageTypeID)
	body.ResetTo(data)
}

func inputReplyToConstructorOffset(data []byte) (int, bool) {
	probe := &bin.Buffer{Buf: data}
	id, err := probe.Uint32()
	if err != nil {
		return 0, false
	}
	flags, err := probe.Int32()
	if err != nil {
		return 0, false
	}
	flagSet := bin.Fields(uint32(flags)) // #nosec G115 -- Telegram flags are a 32-bit wire bitfield.
	switch id {
	case tg.MessagesSendMessageRequestTypeID, tg.MessagesSendMediaRequestTypeID, tg.MessagesSendMultiMediaRequestTypeID:
		if !flagSet.Has(0) {
			return 0, false
		}
		if _, err := tg.DecodeInputPeer(probe); err != nil {
			return 0, false
		}
	case tg.MessagesSaveDraftRequestTypeID:
		if !flagSet.Has(4) {
			return 0, false
		}
	case tg.MessagesForwardMessagesRequestTypeID:
		if !flagSet.Has(22) {
			return 0, false
		}
		if _, err := tg.DecodeInputPeer(probe); err != nil {
			return 0, false
		}
		if err := skipIntegerVector(probe, 4); err != nil {
			return 0, false
		}
		if err := skipIntegerVector(probe, 8); err != nil {
			return 0, false
		}
		if _, err := tg.DecodeInputPeer(probe); err != nil {
			return 0, false
		}
		if flagSet.Has(9) {
			if _, err := probe.Int(); err != nil {
				return 0, false
			}
		}
	default:
		return 0, false
	}
	constructorOffset := len(data) - probe.Len()
	if constructorOffset < 0 || constructorOffset+4 > len(data) {
		return 0, false
	}
	if _, err := probe.PeekID(); err != nil {
		return 0, false
	}
	return constructorOffset, true
}

func skipIntegerVector(b *bin.Buffer, elementSize int) error {
	count, err := b.VectorHeader()
	if err != nil {
		return err
	}
	if elementSize <= 0 || count > b.Len()/elementSize {
		return io.ErrUnexpectedEOF
	}
	b.Skip(count * elementSize)
	return nil
}
