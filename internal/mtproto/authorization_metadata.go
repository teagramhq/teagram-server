package mtproto

import (
	"strings"
	"unicode/utf8"
)

// AuthorizationMetadata holds the bounded initConnection fields used when an
// auth key is bound or refreshed on a connection. It is never added to RPC
// responses by the transport layer.
type AuthorizationMetadata struct {
	DeviceModel   string
	Platform      string
	SystemVersion string
	APIID         int
	AppVersion    string
}

const maxAuthorizationMetadataBytes = 128

func boundedAuthorizationString(value string) string {
	var result strings.Builder
	result.Grow(min(len(value), maxAuthorizationMetadataBytes))
	for len(value) > 0 {
		r, size := utf8.DecodeRuneInString(value)
		if r == utf8.RuneError && size == 1 || r == '\x00' {
			value = value[size:]
			continue
		}
		if result.Len()+size > maxAuthorizationMetadataBytes {
			break
		}
		result.WriteString(value[:size])
		value = value[size:]
	}
	return result.String()
}

func boundedAuthorizationMetadata(metadata AuthorizationMetadata) AuthorizationMetadata {
	metadata.DeviceModel = boundedAuthorizationString(metadata.DeviceModel)
	metadata.Platform = boundedAuthorizationString(metadata.Platform)
	metadata.SystemVersion = boundedAuthorizationString(metadata.SystemVersion)
	metadata.AppVersion = boundedAuthorizationString(metadata.AppVersion)
	return metadata
}

// AuthorizationMetadata returns the bounded device description captured for
// this connection, or the zero value before initConnection has arrived.
func (c *Conn) AuthorizationMetadata() AuthorizationMetadata {
	return c.authorizationMetadata
}

func (c *Conn) setAuthorizationMetadata(metadata AuthorizationMetadata) {
	c.authorizationMetadata = boundedAuthorizationMetadata(metadata)
	c.authorizationMetadataSet = true
}

// RecordAuthorizationBinding records a committed auth-key binding on this
// connection's current frame and observes the transaction's returned owner.
// Call it only after the transaction succeeds; a later per-frame lookup may
// already see a different owner.
func (c *Conn) RecordAuthorizationBinding(userID int64) {
	c.MarkAuthorizationBinding()
	c.frameSignedInUser.Store(userID)
	c.observeAuthorizationOwner(userID)
}

// MarkAuthorizationBinding records a committed auth-key binding on this
// connection's current frame without an owner. The frame's post-dispatch
// refresh reads the committed owner, so a handler that cannot read it still
// records the binding. Call it only after the transaction succeeds.
func (c *Conn) MarkAuthorizationBinding() {
	c.authorizationBindingRecorded = true
}

// observeAuthorizationOwner records the first bound owner this connection sees.
// A later unbind or rebind invalidates its cached metadata for persistence, even
// if the key eventually returns to the same user.
func (c *Conn) observeAuthorizationOwner(userID int64) {
	if userID == 0 {
		if c.authorizationMetadataOwnerSet {
			c.authorizationMetadataOwnerChanged = true
		}
		return
	}
	if !c.authorizationMetadataOwnerSet {
		c.authorizationMetadataOwner = userID
		c.authorizationMetadataOwnerSet = true
		return
	}
	if c.authorizationMetadataOwner != userID {
		c.authorizationMetadataOwnerChanged = true
	}
}

func (c *Conn) canRefreshAuthorizationDetails(userID int64) bool {
	return userID != 0 && c.authorizationMetadataOwnerSet && !c.authorizationMetadataOwnerChanged && c.authorizationMetadataOwner == userID
}
