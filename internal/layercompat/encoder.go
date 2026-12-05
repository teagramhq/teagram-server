// Package layercompat adapts generated TL objects to an older connection layer.
package layercompat

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

const firstLayerWithNewConstructors = 232

var (
	channelType            = reflect.TypeFor[*tg.Channel]()
	channelFullType        = reflect.TypeFor[*tg.ChannelFull]()
	messageType            = reflect.TypeFor[*tg.Message]()
	messageReplyHeaderType = reflect.TypeFor[*tg.MessageReplyHeader]()
	updateShortMessageType = reflect.TypeFor[*tg.UpdateShortMessage]()
	updateShortChatType    = reflect.TypeFor[*tg.UpdateShortChatMessage]()
	usersUserFullType      = reflect.TypeFor[*tg.UsersUserFull]()
)

// ForLayer returns an encoder for the constructor set understood by the
// connection. Unknown and future layers use the current schema.
func ForLayer(enc bin.Encoder, layer int64, known bool) bin.Encoder {
	if enc == nil {
		return enc
	}
	if layered, ok := enc.(interface {
		ForLayer(layer int64, known bool) bin.Encoder
	}); ok {
		return layered.ForLayer(layer, known)
	}
	if !known || layer >= firstLayerWithNewConstructors {
		return enc
	}
	return legacyEncoder{enc: enc}
}

type legacyEncoder struct {
	enc bin.Encoder
}

func (e legacyEncoder) Encode(b *bin.Buffer) error {
	adapted, _ := adapt(reflect.ValueOf(e.enc))
	if !adapted.IsValid() || !adapted.CanInterface() {
		return fmt.Errorf("cannot adapt response encoder %T", e.enc)
	}
	enc, ok := reflect.TypeAssert[bin.Encoder](adapted)
	if !ok {
		return fmt.Errorf("adapted response %T is not an encoder", adapted.Interface())
	}
	return enc.Encode(b)
}

type legacyChannel struct {
	*tg.Channel
}

func (c *legacyChannel) TypeID() uint32 { return 0xd49f34c6 }

func (c *legacyChannel) Encode(b *bin.Buffer) error {
	if c == nil || c.Channel == nil {
		return errors.New("can't encode channel#d49f34c6 as nil")
	}
	b.PutID(c.TypeID())
	return c.EncodeBare(b)
}

type legacyChannelFull struct {
	*tg.ChannelFull
}

func (c *legacyChannelFull) TypeID() uint32 { return 0xa04e8d3a }

func (c *legacyChannelFull) Encode(b *bin.Buffer) error {
	if c == nil || c.ChannelFull == nil {
		return errors.New("can't encode channelFull#a04e8d3a as nil")
	}
	b.PutID(c.TypeID())
	return c.EncodeBare(b)
}

type legacyMessageReplyHeader struct {
	*tg.MessageReplyHeader
}

func (m *legacyMessageReplyHeader) TypeID() uint32 { return 0x1b97dd66 }

func (m *legacyMessageReplyHeader) Encode(b *bin.Buffer) error {
	if m == nil || m.MessageReplyHeader == nil {
		return errors.New("can't encode messageReplyHeader#1b97dd66 as nil")
	}
	b.PutID(m.TypeID())
	return m.EncodeBare(b)
}

type legacyUsersUserFull struct {
	*tg.UsersUserFull
}

func (u *legacyUsersUserFull) Encode(b *bin.Buffer) error {
	if u == nil || u.UsersUserFull == nil {
		return errors.New("can't encode users.userFull as nil")
	}
	b.PutID(tg.UsersUserFullTypeID)
	return u.EncodeBare(b)
}

func (u *legacyUsersUserFull) EncodeBare(b *bin.Buffer) error {
	if u == nil || u.UsersUserFull == nil {
		return errors.New("can't encode users.userFull as nil")
	}
	full := u.FullUser
	full.WalletCard = tg.WalletCard{}
	full.ShareTheme = nil
	full.Flags2.Unset(19)
	full.Flags2.Unset(27)
	full.SetFlags()
	b.PutID(0x06cbe645)
	if err := full.EncodeBare(b); err != nil {
		return fmt.Errorf("encode legacy userFull: %w", err)
	}
	b.PutVectorHeader(len(u.Chats))
	for i, chat := range u.Chats {
		adapted, _ := adapt(reflect.ValueOf(chat))
		if !adapted.IsValid() || !adapted.CanInterface() {
			return fmt.Errorf("encode legacy users.userFull chat %d: invalid object", i)
		}
		object, ok := reflect.TypeAssert[bin.Encoder](adapted)
		if !ok {
			return fmt.Errorf("encode legacy users.userFull chat %d: %T is not an encoder", i, adapted.Interface())
		}
		if err := object.Encode(b); err != nil {
			return fmt.Errorf("encode legacy users.userFull chat %d: %w", i, err)
		}
	}
	b.PutVectorHeader(len(u.Users))
	for i, user := range u.Users {
		if err := user.Encode(b); err != nil {
			return fmt.Errorf("encode users.userFull user %d: %w", i, err)
		}
	}
	return nil
}

func isLeafKind(kind reflect.Kind) bool {
	switch kind {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128,
		reflect.String, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	default:
		return false
	}
}

func adaptReplyHeader(reply tg.MessageReplyHeaderClass) (tg.MessageReplyHeaderClass, bool) {
	if reply == nil {
		return reply, false
	}
	adapted, changed := adapt(reflect.ValueOf(reply))
	if !changed {
		return reply, false
	}
	result, ok := reflect.TypeAssert[tg.MessageReplyHeaderClass](adapted)
	if !ok {
		return reply, false
	}
	return result, true
}

func adaptReplyBearingMessage(value reflect.Value) (reflect.Value, bool) {
	// These message constructors have no other layer-specific fields at v0.166.1.
	switch value.Type() {
	case messageType:
		message, ok := reflect.TypeAssert[*tg.Message](value)
		if !ok || message == nil {
			return value, false
		}
		reply, changed := adaptReplyHeader(message.ReplyTo)
		if !changed {
			return value, false
		}
		result := *message
		result.ReplyTo = reply
		return reflect.ValueOf(&result), true
	case updateShortMessageType:
		message, ok := reflect.TypeAssert[*tg.UpdateShortMessage](value)
		if !ok || message == nil {
			return value, false
		}
		reply, changed := adaptReplyHeader(message.ReplyTo)
		if !changed {
			return value, false
		}
		result := *message
		result.ReplyTo = reply
		return reflect.ValueOf(&result), true
	case updateShortChatType:
		message, ok := reflect.TypeAssert[*tg.UpdateShortChatMessage](value)
		if !ok || message == nil {
			return value, false
		}
		reply, changed := adaptReplyHeader(message.ReplyTo)
		if !changed {
			return value, false
		}
		result := *message
		result.ReplyTo = reply
		return reflect.ValueOf(&result), true
	default:
		return value, false
	}
}

func adapt(value reflect.Value) (reflect.Value, bool) {
	if !value.IsValid() {
		return value, false
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return value, false
		}
		adapted, changed := adapt(value.Elem())
		if !changed {
			return value, false
		}
		if !adapted.IsValid() {
			return reflect.Zero(value.Type()), true
		}
		result := reflect.New(value.Type()).Elem()
		result.Set(adapted)
		return result, true
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return value, false
		}
		switch value.Type() {
		case channelType:
			channelPtr, ok := reflect.TypeAssert[*tg.Channel](value)
			if !ok {
				return value, false
			}
			channel := *channelPtr
			channel.InNews = false
			channel.ForumSidebar = false
			channel.PinnedMsgID = 0
			channel.Flags2.Unset(21)
			channel.Flags2.Unset(22)
			channel.Flags2.Unset(23)
			channel.SetFlags()
			return reflect.ValueOf(&legacyChannel{Channel: &channel}), true
		case channelFullType:
			fullPtr, ok := reflect.TypeAssert[*tg.ChannelFull](value)
			if !ok {
				return value, false
			}
			full := *fullPtr
			full.ShareTheme = nil
			full.Flags2.Unset(25)
			full.SetFlags()
			return reflect.ValueOf(&legacyChannelFull{ChannelFull: &full}), true
		case messageReplyHeaderType:
			headerPtr, ok := reflect.TypeAssert[*tg.MessageReplyHeader](value)
			if !ok {
				return value, false
			}
			header := *headerPtr
			header.QuoteRich = nil
			header.Flags.Unset(14)
			header.SetFlags()
			return reflect.ValueOf(&legacyMessageReplyHeader{MessageReplyHeader: &header}), true
		case usersUserFullType:
			resultPtr, ok := reflect.TypeAssert[*tg.UsersUserFull](value)
			if !ok {
				return value, false
			}
			result := *resultPtr
			return reflect.ValueOf(&legacyUsersUserFull{UsersUserFull: &result}), true
		case messageType, updateShortMessageType, updateShortChatType:
			return adaptReplyBearingMessage(value)
		}
		adapted, changed := adapt(value.Elem())
		if !changed {
			return value, false
		}
		result := reflect.New(value.Type().Elem())
		result.Elem().Set(adapted)
		return result, true
	}
	switch value.Kind() {
	case reflect.Struct:
		var result reflect.Value
		for i := range value.NumField() {
			field := value.Field(i)
			if !field.CanInterface() {
				continue
			}
			adapted, changed := adapt(field)
			if !changed {
				continue
			}
			if !result.IsValid() {
				result = reflect.New(value.Type()).Elem()
				result.Set(value)
			}
			result.Field(i).Set(adapted)
		}
		if !result.IsValid() {
			return value, false
		}
		return result, true
	case reflect.Slice:
		if isLeafKind(value.Type().Elem().Kind()) {
			return value, false
		}
		var result reflect.Value
		for i := range value.Len() {
			item := value.Index(i)
			adapted, changed := adapt(item)
			if !changed {
				continue
			}
			if !result.IsValid() {
				result = reflect.MakeSlice(value.Type(), value.Len(), value.Cap())
				reflect.Copy(result, value)
			}
			result.Index(i).Set(adapted)
		}
		if !result.IsValid() {
			return value, false
		}
		return result, true
	case reflect.Array:
		var result reflect.Value
		for i := range value.Len() {
			item := value.Index(i)
			adapted, changed := adapt(item)
			if !changed {
				continue
			}
			if !result.IsValid() {
				result = reflect.New(value.Type()).Elem()
				result.Set(value)
			}
			result.Index(i).Set(adapted)
		}
		if !result.IsValid() {
			return value, false
		}
		return result, true
	default:
		return value, false
	}
}

var (
	_ tg.ChatClass               = (*legacyChannel)(nil)
	_ tg.ChatFullClass           = (*legacyChannelFull)(nil)
	_ tg.MessageReplyHeaderClass = (*legacyMessageReplyHeader)(nil)
)
