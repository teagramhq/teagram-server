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
	messageReplyHeaderType = reflect.TypeFor[*tg.MessageReplyHeader]()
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
	adapted := adapt(reflect.ValueOf(e.enc))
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
		adapted := adapt(reflect.ValueOf(chat))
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

func adapt(value reflect.Value) reflect.Value {
	if !value.IsValid() {
		return value
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return value
		}
		adapted := adapt(value.Elem())
		if !adapted.IsValid() {
			return reflect.Zero(value.Type())
		}
		result := reflect.New(value.Type()).Elem()
		result.Set(adapted)
		return result
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return value
		}
		switch value.Type() {
		case channelType:
			channelPtr, ok := reflect.TypeAssert[*tg.Channel](value)
			if !ok {
				return value
			}
			channel := *channelPtr
			channel.InNews = false
			channel.ForumSidebar = false
			channel.PinnedMsgID = 0
			channel.Flags2.Unset(21)
			channel.Flags2.Unset(22)
			channel.Flags2.Unset(23)
			channel.SetFlags()
			return reflect.ValueOf(&legacyChannel{Channel: &channel})
		case channelFullType:
			fullPtr, ok := reflect.TypeAssert[*tg.ChannelFull](value)
			if !ok {
				return value
			}
			full := *fullPtr
			full.ShareTheme = nil
			full.Flags2.Unset(25)
			full.SetFlags()
			return reflect.ValueOf(&legacyChannelFull{ChannelFull: &full})
		case messageReplyHeaderType:
			headerPtr, ok := reflect.TypeAssert[*tg.MessageReplyHeader](value)
			if !ok {
				return value
			}
			header := *headerPtr
			header.QuoteRich = nil
			header.Flags.Unset(14)
			header.SetFlags()
			return reflect.ValueOf(&legacyMessageReplyHeader{MessageReplyHeader: &header})
		case usersUserFullType:
			resultPtr, ok := reflect.TypeAssert[*tg.UsersUserFull](value)
			if !ok {
				return value
			}
			result := *resultPtr
			return reflect.ValueOf(&legacyUsersUserFull{UsersUserFull: &result})
		}
		result := reflect.New(value.Type().Elem())
		result.Elem().Set(adapt(value.Elem()))
		return result
	}
	switch value.Kind() {
	case reflect.Struct:
		result := reflect.New(value.Type()).Elem()
		result.Set(value)
		for i := range value.NumField() {
			field := value.Field(i)
			if !result.Field(i).CanSet() || !field.CanInterface() {
				continue
			}
			result.Field(i).Set(adapt(field))
		}
		return result
	case reflect.Slice:
		if value.IsNil() {
			return value
		}
		result := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := range value.Len() {
			result.Index(i).Set(adapt(value.Index(i)))
		}
		return result
	case reflect.Array:
		result := reflect.New(value.Type()).Elem()
		result.Set(value)
		for i := range value.Len() {
			result.Index(i).Set(adapt(value.Index(i)))
		}
		return result
	default:
		return value
	}
}

var (
	_ tg.ChatClass               = (*legacyChannel)(nil)
	_ tg.ChatFullClass           = (*legacyChannelFull)(nil)
	_ tg.MessageReplyHeaderClass = (*legacyMessageReplyHeader)(nil)
)
