package mtproto

import (
	"context"
	"io"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
)

type keyBindingTestTransport struct {
	mu     sync.Mutex
	frames [][]byte
}

func (t *keyBindingTestTransport) Send(_ context.Context, b *bin.Buffer) error {
	t.mu.Lock()
	t.frames = append(t.frames, slices.Clone(b.Raw()))
	t.mu.Unlock()
	return nil
}

func (*keyBindingTestTransport) Recv(context.Context, *bin.Buffer) error { return io.EOF }
func (*keyBindingTestTransport) Close() error                            { return nil }

func (t *keyBindingTestTransport) frameCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.frames)
}

type queuedKeyChangePushEncoder struct{ ready chan<- struct{} }

func (e queuedKeyChangePushEncoder) Encode(b *bin.Buffer) error {
	e.ready <- struct{}{}
	return (&mt.Pong{PingID: 1}).Encode(b)
}

func TestQueuedPushIsDroppedAcrossAuthKeyChange(t *testing.T) {
	t.Parallel()

	makeKey := func(seed byte) crypto.AuthKey {
		var value crypto.Key
		for i := range value {
			value[i] = byte(i) + seed
		}
		return value.WithID()
	}
	previousKey, nextKey := makeKey(1), makeKey(2)
	transport := &keyBindingTestTransport{}
	conn := NewTestConn(transport, previousKey)
	conn.setOwner(7)
	previousAuthKeyID := AuthKeyIDInt64(previousKey.ID)
	nextAuthKeyID := AuthKeyIDInt64(nextKey.ID)

	// Pause the key transition while it holds writeMu, then queue a push from
	// the previous binding. Its cipher and authorization identities must have
	// been published together before the writer lock is released.
	conn.rpcOutcomeMu.Lock()
	released := false
	defer func() {
		if !released {
			conn.rpcOutcomeMu.Unlock()
		}
	}()
	setDone := make(chan struct{})
	go func() {
		conn.setKeyWithIdentity(NewPermanentAuthKeyResolution(nextKey, 0, false, PendingLogin{}))
		close(setDone)
	}()

	lockDeadline := time.NewTimer(time.Second)
	defer lockDeadline.Stop()
	for conn.writeMu.TryLock() {
		conn.writeMu.Unlock()
		select {
		case <-lockDeadline.C:
			t.Fatal("auth-key transition did not acquire the writer lock")
		default:
			runtime.Gosched()
		}
	}
	identityDeadline := time.NewTimer(time.Second)
	defer identityDeadline.Stop()
	for {
		if authKeyID, _ := conn.SessionIdentity(); authKeyID == nextAuthKeyID {
			break
		}
		select {
		case <-identityDeadline.C:
			t.Fatal("auth-key transition did not publish its new binding")
		default:
			runtime.Gosched()
		}
	}
	publishedTogether := conn.AuthKeyID() == nextAuthKeyID && conn.CipherAuthKeyID() == nextAuthKeyID

	encoded := make(chan struct{}, 1)
	type pushResult struct {
		pushed bool
		err    error
	}
	pushDone := make(chan pushResult, 1)
	go func() {
		pushed, err := conn.PushToBinding(
			context.Background(), 7, previousAuthKeyID, 123,
			queuedKeyChangePushEncoder{ready: encoded}, 0,
		)
		pushDone <- pushResult{pushed: pushed, err: err}
	}()
	select {
	case <-encoded:
	case <-time.After(time.Second):
		t.Fatal("queued push did not encode its payload")
	}
	// Keep writeMu contended long enough for the push to queue behind the
	// identity transition before releasing the outcome lock.
	time.Sleep(10 * time.Millisecond)
	conn.rpcOutcomeMu.Unlock()
	released = true

	select {
	case <-setDone:
	case <-time.After(time.Second):
		t.Fatal("auth-key transition did not finish")
	}
	select {
	case result := <-pushDone:
		if result.err != nil {
			t.Fatalf("queued push: %v", result.err)
		}
		if result.pushed {
			t.Fatal("queued push for the previous auth-key binding was written")
		}
	case <-time.After(time.Second):
		t.Fatal("queued push did not finish")
	}
	if got := transport.frameCount(); got != 0 {
		t.Fatalf("transport writes = %d, want 0 for the stale push", got)
	}
	if !publishedTogether {
		t.Fatal("cipher and authorization key IDs were not published together under the writer lock")
	}
}

// TestInstallingUnboundTemporaryKeyDisownsBeforePushes covers a socket that
// leaves its permanent key for an unbound temporary key. The cipher change
// clears the previous owner under the same writer lock, so a push for that
// owner cannot be encrypted with the unbound key.
func TestInstallingUnboundTemporaryKeyDisownsBeforePushes(t *testing.T) {
	t.Parallel()

	var permRaw, tempRaw crypto.Key
	for i := range permRaw {
		permRaw[i] = byte(i) + 1
		tempRaw[i] = byte(i) + 2
	}
	perm, temp := permRaw.WithID(), tempRaw.WithID()
	transport := &keyBindingTestTransport{}
	conn := NewTestConn(transport, perm)
	conn.setOwner(7)

	conn.setKeyWithIdentity(NewTemporaryAuthKeyResolution(
		temp, AuthKeyIDInt64(temp.ID), 0, false, PendingLogin{}, time.Now().Add(time.Hour),
	))

	pushed, err := conn.PushTo(context.Background(), 7, &mt.Pong{PingID: 1}, 0)
	if err != nil {
		t.Fatalf("push after the switch: %v", err)
	}
	if pushed {
		t.Fatal("push for the previous owner was written under the unbound temporary key")
	}
	if got := transport.frameCount(); got != 0 {
		t.Fatalf("transport writes = %d, want 0", got)
	}
}

// TestSwitchToTemporaryKeyOfSameUserDisownsBeforePushes covers a socket that
// moves from permanent key A to a temporary key bound to another permanent key
// of the same user. The resolved user does not change, but the authorization
// key does, so the socket is disowned until registration is checked again
// after the frame. A push for the user must not be written under the new key.
func TestSwitchToTemporaryKeyOfSameUserDisownsBeforePushes(t *testing.T) {
	t.Parallel()

	perm := switchTestKey(0x10)
	permB := switchTestKey(0x40)
	temp := switchTestKey(0x80)
	transport := &keyBindingTestTransport{}
	conn := NewTestConn(transport, perm)
	conn.setOwner(7)

	conn.setKeyWithIdentity(NewTemporaryAuthKeyResolution(
		temp, AuthKeyIDInt64(permB.ID), 7, false, PendingLogin{}, time.Now().Add(time.Hour),
	))

	pushed, err := conn.PushTo(context.Background(), 7, &mt.Pong{PingID: 1}, 0)
	if err != nil {
		t.Fatalf("push after the switch: %v", err)
	}
	if pushed {
		t.Fatal("push for the user was written under a temporary key bound to another authorization key before registration was checked")
	}
	if got := transport.frameCount(); got != 0 {
		t.Fatalf("transport writes = %d, want 0", got)
	}
}
