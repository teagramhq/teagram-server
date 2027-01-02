// Package layercompat adapts generated TL objects to an older connection layer.
package layercompat

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

const (
	firstLayerWithNewConstructors = 232
	firstLayerWithLayer234Forms   = 234
	firstLayerWithLayer235Forms   = 235

	// userFull as layers 232 to 234 know it, before layer 235 added a field.
	userFullLayer234TypeID = 0xb90c2afd
)

// Tier is the constructor set that a connection's declared layer decodes.
type Tier uint8

const (
	// TierCurrent is the current schema: declared layer 235 and up.
	TierCurrent Tier = iota
	// TierLayer234 covers layer 234.
	TierLayer234
	// TierLayer233 covers layers 232 and 233.
	TierLayer233
	// TierLayer231 covers layer 231 and below, or no declared layer.
	TierLayer231
)

// TierFor maps a declared layer to its constructor set. A connection that has
// declared none gets the layer-231 set, because a client may declare its layer
// once per session and not again after a reconnect. Declared layers newer than
// the known ones use the current schema.
func TierFor(layer int64, known bool) Tier {
	switch {
	case !known || layer < firstLayerWithNewConstructors:
		return TierLayer231
	case layer < firstLayerWithLayer234Forms:
		return TierLayer233
	case layer < firstLayerWithLayer235Forms:
		return TierLayer234
	default:
		return TierCurrent
	}
}

var (
	channelType            = reflect.TypeFor[*tg.Channel]()
	channelFullType        = reflect.TypeFor[*tg.ChannelFull]()
	messageType            = reflect.TypeFor[*tg.Message]()
	messageClassSliceType  = reflect.TypeFor[[]tg.MessageClass]()
	chatClassSliceType     = reflect.TypeFor[[]tg.ChatClass]()
	userClassSliceType     = reflect.TypeFor[[]tg.UserClass]()
	messageReplyHeaderType = reflect.TypeFor[*tg.MessageReplyHeader]()
	inputReplyToType       = reflect.TypeFor[*tg.InputReplyToMessage]()
	updateClassSliceType   = reflect.TypeFor[[]tg.UpdateClass]()
	updateShortMessageType = reflect.TypeFor[*tg.UpdateShortMessage]()
	updateShortChatType    = reflect.TypeFor[*tg.UpdateShortChatMessage]()
	usersUserFullType      = reflect.TypeFor[*tg.UsersUserFull]()
)

type layeredEncoder interface {
	ForLayer(layer int64, known bool) bin.Encoder
}

type layerDependencyReporter interface {
	LayerDependent() bool
}

// DependsOnLayer reports whether an older constructor set changes the payload.
// Wrappers can report the dependency of their payload; other custom
// encoders select their own form and need the actual layer.
func DependsOnLayer(enc bin.Encoder) bool {
	if reporter, ok := enc.(layerDependencyReporter); ok {
		return reporter.LayerDependent()
	}
	if _, ok := enc.(layeredEncoder); ok {
		return true
	}
	// The layer-231 set also covers every change made by the later ones.
	_, changed := TierLayer231.adapt(reflect.ValueOf(enc))
	return changed
}

// ForLayer returns an encoder for the constructor set understood by the
// connection, as chosen by TierFor.
func ForLayer(enc bin.Encoder, layer int64, known bool) bin.Encoder {
	if enc == nil {
		return enc
	}
	if layered, ok := enc.(layeredEncoder); ok {
		return layered.ForLayer(layer, known)
	}
	switch tier := TierFor(layer, known); tier {
	case TierCurrent:
		return enc
	case TierLayer234:
		// Of the results, layer 235 changed userFull alone, and users.userFull
		// is never nested in another result.
		if full, ok := enc.(*tg.UsersUserFull); ok && full != nil {
			return &legacyUsersUserFull{UsersUserFull: full, tier: tier}
		}
		return enc
	default:
		return legacyEncoder{enc: enc, tier: tier}
	}
}

type legacyEncoder struct {
	enc  bin.Encoder
	tier Tier
}

func (e legacyEncoder) Encode(b *bin.Buffer) error {
	adapted, _ := e.tier.adapt(reflect.ValueOf(e.enc))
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

func adaptLegacyChannel(channel *tg.Channel) *legacyChannel {
	result := *channel
	result.InNews = false
	result.ForumSidebar = false
	result.PinnedMsgID = 0
	result.Flags2.Unset(21)
	result.Flags2.Unset(22)
	result.Flags2.Unset(23)
	result.SetFlags()
	return &legacyChannel{Channel: &result}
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
	tg.MessageReplyHeader
}

func (m *legacyMessageReplyHeader) TypeID() uint32 { return 0x1b97dd66 }

func (m *legacyMessageReplyHeader) Encode(b *bin.Buffer) error {
	if m == nil {
		return errors.New("can't encode messageReplyHeader#1b97dd66 as nil")
	}
	b.PutID(m.TypeID())
	return m.EncodeBare(b)
}

func (m *legacyMessageReplyHeader) EncodeBare(b *bin.Buffer) error {
	if m == nil {
		return errors.New("can't encode messageReplyHeader#1b97dd66 as nil")
	}
	return m.MessageReplyHeader.EncodeBare(b)
}

type legacyInputReplyToMessage struct {
	*tg.InputReplyToMessage
}

func (r *legacyInputReplyToMessage) TypeID() uint32 { return 0x3bd4b7c2 }

func (r *legacyInputReplyToMessage) Encode(b *bin.Buffer) error {
	if r == nil || r.InputReplyToMessage == nil {
		return errors.New("can't encode inputReplyToMessage#3bd4b7c2 as nil")
	}
	b.PutID(r.TypeID())
	return r.EncodeBare(b)
}

type legacyUsersUserFull struct {
	*tg.UsersUserFull

	tier Tier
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
	full.BotProfileWidget = tg.BotProfileWidget{}
	full.Flags2.Unset(28)
	if u.tier == TierLayer231 {
		full.WalletCard = tg.WalletCard{}
		full.ShareTheme = nil
		full.Flags2.Unset(19)
		full.Flags2.Unset(27)
		full.SetFlags()
		b.PutID(0x06cbe645)
	} else {
		b.PutID(userFullLayer234TypeID)
	}
	// Layer 234 has the current peerSettings; layers below it have the older one.
	var err error
	if u.tier == TierLayer234 {
		err = full.EncodeBare(b)
	} else {
		err = encodeUserFull(b, &full)
	}
	if err != nil {
		return fmt.Errorf("encode legacy userFull: %w", err)
	}
	b.PutVectorHeader(len(u.Chats))
	for i, chat := range u.Chats {
		if chat == nil {
			return fmt.Errorf("encode legacy users.userFull chat %d: invalid object", i)
		}
		adapted, _ := u.tier.adaptChatClass(chat)
		if err := adapted.Encode(b); err != nil {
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

func (t Tier) adaptReplyHeader(reply tg.MessageReplyHeaderClass) (tg.MessageReplyHeaderClass, bool) {
	header, ok := reply.(*tg.MessageReplyHeader)
	if t != TierLayer231 || !ok || header == nil {
		return reply, false
	}
	return adaptLegacyMessageReplyHeader(header), true
}

func adaptLegacyMessageReplyHeader(header *tg.MessageReplyHeader) *legacyMessageReplyHeader {
	result := *header
	result.QuoteRich = nil
	result.Flags.Unset(14)
	result.SetFlags()
	return &legacyMessageReplyHeader{MessageReplyHeader: result}
}

func (t Tier) adaptMessage(message *tg.Message) (*tg.Message, bool) {
	if message == nil {
		return message, false
	}
	reply, changed := t.adaptReplyHeader(message.ReplyTo)
	if !changed {
		return message, false
	}
	result := *message
	result.ReplyTo = reply
	return &result, true
}

func (t Tier) adaptReplyBearingMessage(value reflect.Value) (reflect.Value, bool) {
	if !value.IsValid() || !value.CanInterface() {
		return value, false
	}
	// These message constructors have no other layer-specific fields at v0.180.0.
	switch message := value.Interface().(type) {
	case *tg.Message:
		adapted, changed := t.adaptMessage(message)
		if changed {
			return reflect.ValueOf(adapted), true
		}
	case *tg.UpdateShortMessage:
		if message == nil {
			return value, false
		}
		reply, changed := t.adaptReplyHeader(message.ReplyTo)
		if !changed {
			return value, false
		}
		result := *message
		result.ReplyTo = reply
		return reflect.ValueOf(&result), true
	case *tg.UpdateShortChatMessage:
		if message == nil {
			return value, false
		}
		reply, changed := t.adaptReplyHeader(message.ReplyTo)
		if !changed {
			return value, false
		}
		result := *message
		result.ReplyTo = reply
		return reflect.ValueOf(&result), true
	}
	return value, false
}

func (t Tier) adaptMessageClass(message tg.MessageClass) (tg.MessageClass, bool) {
	if current, ok := message.(*tg.Message); ok {
		return t.adaptMessage(current)
	}
	adapted, changed := t.adapt(reflect.ValueOf(message))
	if !changed {
		return message, false
	}
	result, ok := reflect.TypeAssert[tg.MessageClass](adapted)
	if !ok {
		return message, false
	}
	return result, true
}

func (t Tier) adaptMessageClasses(messages []tg.MessageClass) ([]tg.MessageClass, bool) {
	var result []tg.MessageClass
	for i, message := range messages {
		adapted, changed := t.adaptMessageClass(message)
		if !changed {
			continue
		}
		if result == nil {
			result = make([]tg.MessageClass, len(messages))
			copy(result, messages)
		}
		result[i] = adapted
	}
	if result == nil {
		return messages, false
	}
	return result, true
}

func (t Tier) adaptChatClass(chat tg.ChatClass) (tg.ChatClass, bool) {
	channel, ok := chat.(*tg.Channel)
	if t != TierLayer231 || !ok || channel == nil {
		return chat, false
	}
	return adaptLegacyChannel(channel), true
}

func (t Tier) adaptChatClasses(chats []tg.ChatClass) ([]tg.ChatClass, bool) {
	var result []tg.ChatClass
	for i, chat := range chats {
		adapted, changed := t.adaptChatClass(chat)
		if !changed {
			continue
		}
		if result == nil {
			result = make([]tg.ChatClass, len(chats))
			copy(result, chats)
		}
		result[i] = adapted
	}
	if result == nil {
		return chats, false
	}
	return result, true
}

func (t Tier) adaptUpdate(update tg.UpdateClass) (tg.UpdateClass, bool) {
	var message tg.MessageClass
	switch current := update.(type) {
	case *tg.UpdateNewMessage:
		if current == nil {
			return update, false
		}
		message = current.Message
	case *tg.UpdateNewChannelMessage:
		if current == nil {
			return update, false
		}
		message = current.Message
	default:
		adapted, changed := t.adapt(reflect.ValueOf(update))
		if !changed {
			return update, false
		}
		result, ok := reflect.TypeAssert[tg.UpdateClass](adapted)
		if !ok {
			return update, false
		}
		return result, true
	}
	adapted, changed := t.adaptMessageClass(message)
	if !changed {
		return update, false
	}
	switch current := update.(type) {
	case *tg.UpdateNewMessage:
		result := *current
		result.Message = adapted
		return &result, true
	case *tg.UpdateNewChannelMessage:
		result := *current
		result.Message = adapted
		return &result, true
	default:
		return update, false
	}
}

func (t Tier) adaptUpdates(updates []tg.UpdateClass) ([]tg.UpdateClass, bool) {
	var result []tg.UpdateClass
	for i, update := range updates {
		adapted, changed := t.adaptUpdate(update)
		if !changed {
			continue
		}
		if result == nil {
			result = make([]tg.UpdateClass, len(updates))
			copy(result, updates)
		}
		result[i] = adapted
	}
	if result == nil {
		return updates, false
	}
	return result, true
}

func (t Tier) adapt(value reflect.Value) (reflect.Value, bool) {
	if !value.IsValid() {
		return value, false
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return value, false
		}
		adapted, changed := t.adapt(value.Elem())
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
		if value.Type() == usersUserFullType {
			resultPtr, ok := reflect.TypeAssert[*tg.UsersUserFull](value)
			if !ok {
				return value, false
			}
			result := *resultPtr
			return reflect.ValueOf(&legacyUsersUserFull{UsersUserFull: &result, tier: t}), true
		}
		if t == TierLayer231 {
			switch value.Type() {
			case channelType:
				channelPtr, ok := reflect.TypeAssert[*tg.Channel](value)
				if !ok {
					return value, false
				}
				return reflect.ValueOf(adaptLegacyChannel(channelPtr)), true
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
				return reflect.ValueOf(adaptLegacyMessageReplyHeader(headerPtr)), true
			case inputReplyToType:
				replyPtr, ok := reflect.TypeAssert[*tg.InputReplyToMessage](value)
				if !ok {
					return value, false
				}
				reply := *replyPtr
				reply.QuoteRich = nil
				reply.Flags.Unset(8)
				return reflect.ValueOf(&legacyInputReplyToMessage{InputReplyToMessage: &reply}), true
			case messageType, updateShortMessageType, updateShortChatType:
				return t.adaptReplyBearingMessage(value)
			}
		}
		// Adapt what is nested first, then this object's own layer-233 form.
		adapted, changed := t.adapt(value.Elem())
		if changed {
			result := reflect.New(value.Type().Elem())
			result.Elem().Set(adapted)
			value = result
		}
		if older, ok := layer233Form(value.Interface()); ok {
			return reflect.ValueOf(older), true
		}
		return value, changed
	}
	switch value.Kind() {
	case reflect.Struct:
		var result reflect.Value
		for i := range value.NumField() {
			field := value.Field(i)
			if !field.CanInterface() {
				continue
			}
			adapted, changed := t.adapt(field)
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
		if value.Type() == userClassSliceType {
			return value, false
		}
		// Messages and chats hold nothing that changed after layer 231.
		if t != TierLayer231 && (value.Type() == messageClassSliceType || value.Type() == chatClassSliceType) {
			return value, false
		}
		if value.Type() == chatClassSliceType {
			chats, ok := reflect.TypeAssert[[]tg.ChatClass](value)
			if !ok {
				return value, false
			}
			adapted, changed := t.adaptChatClasses(chats)
			if !changed {
				return value, false
			}
			return reflect.ValueOf(adapted), true
		}
		if value.Type() == messageClassSliceType {
			messages, ok := reflect.TypeAssert[[]tg.MessageClass](value)
			if !ok {
				return value, false
			}
			adapted, changed := t.adaptMessageClasses(messages)
			if !changed {
				return value, false
			}
			return reflect.ValueOf(adapted), true
		}
		if value.Type() == updateClassSliceType {
			updates, ok := reflect.TypeAssert[[]tg.UpdateClass](value)
			if !ok {
				return value, false
			}
			adapted, changed := t.adaptUpdates(updates)
			if !changed {
				return value, false
			}
			return reflect.ValueOf(adapted), true
		}
		if isLeafKind(value.Type().Elem().Kind()) {
			return value, false
		}
		var result reflect.Value
		for i := range value.Len() {
			item := value.Index(i)
			adapted, changed := t.adapt(item)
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
			adapted, changed := t.adapt(item)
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
	_ tg.InputReplyToClass       = (*legacyInputReplyToMessage)(nil)
)
