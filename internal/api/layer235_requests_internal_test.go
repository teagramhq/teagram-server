package api

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"math"
	"reflect"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// The wire bytes here are requests as gotd v0.168.0, a layer-234 release,
// encodes them.
const (
	joinChannelLayer234Wire = "221e6a7f28ec5af307000000000000000800000000000000"
	readMetricsLayer234Wire = "e6c56740fcbbbc270700000000000000080000000000000015c4b51c01000000" +
		"95442b4001000000020000000000000003000000040000000500000006000000"
)

func wireBuffer(t *testing.T, wire string) *bin.Buffer {
	t.Helper()
	raw, err := hex.DecodeString(wire)
	if err != nil {
		t.Fatalf("decode wire bytes: %v", err)
	}
	return &bin.Buffer{Buf: raw}
}

func TestDecodeJoinChannelReadsBothForms(t *testing.T) {
	t.Parallel()
	want := &tg.InputChannel{ChannelID: 7, AccessHash: 8}
	var current bin.Buffer
	if err := (&tg.ChannelsJoinChannelRequest{ForNews: true, Channel: want}).Encode(&current); err != nil {
		t.Fatalf("encode current join: %v", err)
	}
	for name, body := range map[string]*bin.Buffer{
		"layer 234": wireBuffer(t, joinChannelLayer234Wire),
		"layer 235": &current,
	} {
		got, err := decodeJoinChannel(body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if channel, ok := got.(*tg.InputChannel); !ok || *channel != *want {
			t.Errorf("%s channel = %v, want %v", name, got, want)
		}
		if body.Len() != 0 {
			t.Errorf("%s left %d bytes", name, body.Len())
		}
	}
}

func TestDecodeReadMetricsPeerReadsBothElementForms(t *testing.T) {
	t.Parallel()
	old := wireBuffer(t, readMetricsLayer234Wire).Raw()
	// id, inputPeerChannel and the vector id, then the count and one metric.
	header, element := old[:28], old[32:]

	var current bin.Buffer
	metric := tg.InputMessageReadMetric{MsgID: 1, ViewID: 2}
	metric.SetRecommendationID(235)
	metric.SetRecommendationRank(1)
	metric.SetRecommendationRole("role")
	metric.SetSurface("surface")
	metric.SetEventTime(2)
	if err := metric.Encode(&current); err != nil {
		t.Fatalf("encode current metric: %v", err)
	}
	mixed := &bin.Buffer{Buf: append([]byte(nil), header...)}
	mixed.PutInt(3)
	mixed.Put(element)
	mixed.Put(current.Buf)
	mixed.Put(element)

	for name, body := range map[string]*bin.Buffer{
		"layer 234": wireBuffer(t, readMetricsLayer234Wire),
		"mixed":     mixed,
	} {
		peer, err := decodeReadMetricsPeer(body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if channel, ok := peer.(*tg.InputPeerChannel); !ok || channel.ChannelID != 7 || channel.AccessHash != 8 {
			t.Errorf("%s peer = %v, want channel 7", name, peer)
		}
		if body.Len() != 0 {
			t.Errorf("%s left %d bytes", name, body.Len())
		}
	}
}

// A count the body does not back is refused, and nothing is allocated for it.
// Not parallel: testing.AllocsPerRun forbids it.
func TestDecodeReadMetricsPeerRejectsBadBodies(t *testing.T) {
	old := wireBuffer(t, readMetricsLayer234Wire).Raw()
	huge := append([]byte(nil), old[:28]...)
	huge = append(huge, 0xff, 0xff, 0xff, 0x7f)
	negative := append([]byte(nil), old[:28]...)
	negative = append(negative, 0xff, 0xff, 0xff, 0xff)
	unknown := append([]byte(nil), old...)
	unknown[32] ^= math.MaxUint8

	for name, wire := range map[string][]byte{
		"huge count":       huge,
		"negative count":   negative,
		"truncated metric": old[:len(old)-4],
		"unknown metric":   unknown,
		"other method":     wireBuffer(t, joinChannelLayer234Wire).Raw(),
	} {
		if _, err := decodeReadMetricsPeer(&bin.Buffer{Buf: wire}); err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
	allocs := testing.AllocsPerRun(10, func() {
		if _, err := decodeReadMetricsPeer(&bin.Buffer{Buf: huge}); err == nil {
			t.Error("huge count decoded")
		}
	})
	if allocs > 20 {
		t.Errorf("huge count made %.0f allocations", allocs)
	}
}

// joinChannelLayer234 and readMetricsLayer234 encode the two requests as a
// client of layer 234 and below sends them.
type joinChannelLayer234 struct{ channel tg.InputChannelClass }

func (r joinChannelLayer234) Encode(b *bin.Buffer) error {
	b.PutID(0x7f6a1e22)
	return r.channel.Encode(b)
}

type readMetricsLayer234 struct{ peer tg.InputPeerClass }

func (r readMetricsLayer234) Encode(b *bin.Buffer) error {
	b.PutID(tg.MessagesReportReadMetricsRequestTypeID)
	if err := r.peer.Encode(b); err != nil {
		return err
	}
	b.PutVectorHeader(1)
	b.PutID(0x402b4495)
	b.PutInt(1)
	b.PutLong(2)
	for _, v := range []int{3, 4, 5, 6} {
		b.PutInt(v)
	}
	return nil
}

// TestLayerConnectionsJoinReadAndLoadDialogs drives layer-233, layer-234 and
// layer-237 connections through channel join, read metrics and dialog load,
// each with the request forms its layer sends.
func TestLayerConnectionsJoinReadAndLoadDialogs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("blob store: %v", err)
	}
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	user := func(phone string) store.User {
		t.Helper()
		u, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		return u
	}
	creator := user("+15551295300")
	public, err := s.CreateChannel(ctx, creator.ID, "Public broadcast", "about", false)
	if err != nil {
		t.Fatalf("create public channel: %v", err)
	}
	if err := s.ClaimChannelUsername(ctx, public.ID, "layerjoin"); err != nil {
		t.Fatalf("claim username: %v", err)
	}
	private, err := s.CreateChannel(ctx, creator.ID, "Private broadcast", "about", false)
	if err != nil {
		t.Fatalf("create private channel: %v", err)
	}

	h := testHandlers(s)
	dispatcher := New(s, 2, &tg.Config{}, slog.New(slog.DiscardHandler), false, TestMaxFileBytes, blobs, TestMaxUserStorageBytes, h.peers, h.photos, config.RateLimitsConfig{}, config.RegistrationClosed)

	type client struct {
		name      string
		layer     int
		user      store.User
		conn      *mtproto.Conn
		key       crypto.AuthKey
		transport *recordingNotifyTransport
		msgID     int64
	}
	// Layer 0 declares none.
	connect := func(name string, layer int, u store.User, seed byte) *client {
		t.Helper()
		c := &client{name: name, layer: layer, user: u, key: retryTestKey(seed), transport: &recordingNotifyTransport{}, msgID: 1 << 32}
		c.conn = mtproto.NewTestConn(c.transport, c.key)
		c.conn.SetOwner(u.ID)
		if layer != 0 {
			declareLayerForTest(t, c.conn, layer)
		}
		return c
	}
	call := func(c *client, request bin.Encoder) []byte {
		t.Helper()
		var body bin.Buffer
		if err := request.Encode(&body); err != nil {
			t.Fatalf("encode %T: %v", request, err)
		}
		c.msgID += 4
		start := c.transport.count()
		if err := dispatcher.OnMessage(c.conn, &mtproto.Request{
			KeyKind:   mtproto.AuthKeyPermanent,
			AuthKeyID: c.key.ID, UserID: c.user.ID, SessionID: 1, MsgID: c.msgID, Buf: &body, Ctx: ctx,
		}); err != nil {
			t.Fatalf("%s dispatch %T: %v", c.name, request, err)
		}
		return rpcResultPayload(t, c.key, c.transport.framesFrom(start), c.msgID)
	}
	refusal := func(c *client, request bin.Encoder) string {
		t.Helper()
		var rpc mt.RPCError
		if err := rpc.Decode(&bin.Buffer{Buf: call(c, request)}); err != nil {
			t.Fatalf("%s %T was not refused: %v", c.name, request, err)
		}
		return rpc.ErrorMessage
	}
	channel := func(c *client, id int64) *tg.InputChannel {
		return &tg.InputChannel{ChannelID: id, AccessHash: h.peers.Derive(c.user.ID, peerhash.KindChannel, id)}
	}
	peer := func(c *client, id int64) *tg.InputPeerChannel {
		return &tg.InputPeerChannel{ChannelID: id, AccessHash: channel(c, id).AccessHash}
	}
	join := func(c *client, in tg.InputChannelClass, forNews bool) bin.Encoder {
		if c.layer < 235 {
			return joinChannelLayer234{channel: in}
		}
		return &tg.ChannelsJoinChannelRequest{ForNews: forNews, Channel: in}
	}
	metrics := func(c *client, in tg.InputPeerClass) bin.Encoder {
		if c.layer < 235 {
			return readMetricsLayer234{peer: in}
		}
		metric := tg.InputMessageReadMetric{MsgID: 1, ViewID: 2}
		metric.SetRecommendationID(235)
		metric.SetRecommendationRank(1)
		metric.SetRecommendationRole("role")
		metric.SetSurface("surface")
		metric.SetEventTime(2)
		return &tg.MessagesReportReadMetricsRequest{Peer: in, Metrics: []tg.InputMessageReadMetric{metric}}
	}

	clients := []*client{
		connect("layer 233", 233, user("+15551295301"), 51),
		connect("layer 234", 234, user("+15551295302"), 52),
		connect("layer 237", 237, user("+15551295303"), 53),
		connect("layer 237 from News", 237, user("+15551295304"), 54),
	}

	// What each member is told, without the parts that differ by account.
	type joined struct {
		updates []tg.UpdateClass
		title   string
		left    bool
	}
	var first *joined
	for i, c := range clients {
		body := call(c, join(c, channel(c, public.ID), i == 3))
		var result tg.MessagesChatInviteJoinResultOk
		if err := result.Decode(&bin.Buffer{Buf: body}); err != nil {
			t.Fatalf("%s join: %v (%x)", c.name, err, body)
		}
		updates, ok := result.Updates.(*tg.Updates)
		if !ok || len(updates.Chats) != 1 {
			t.Fatalf("%s join updates = %v", c.name, result.Updates)
		}
		chat, ok := updates.Chats[0].(*tg.Channel)
		if !ok {
			t.Fatalf("%s join chat = %T", c.name, updates.Chats[0])
		}
		got := &joined{updates: updates.Updates, title: chat.Title, left: chat.Left}
		if first == nil {
			first = got
		} else if !reflect.DeepEqual(got, first) {
			t.Errorf("%s join = %+v, want %+v", c.name, got, first)
		}
		if _, found, err := s.ChannelMemberOf(ctx, public.ID, c.user.ID); err != nil || !found {
			t.Fatalf("%s membership: found=%v err=%v", c.name, found, err)
		}
	}

	outsider := []*client{
		connect("layer 234 outsider", 234, user("+15551295305"), 55),
		connect("layer 237 outsider", 237, user("+15551295306"), 56),
	}
	for _, c := range clients {
		var ok tg.BoolTrue
		if err := ok.Decode(&bin.Buffer{Buf: call(c, metrics(c, peer(c, public.ID)))}); err != nil {
			t.Errorf("%s read metrics: %v", c.name, err)
		}
		body := call(c, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 20})
		want := uint32(tg.MessagesDialogsTypeID)
		if c.layer == 233 {
			want = 0x15ba6c40
		}
		if got := binary.LittleEndian.Uint32(body); got != want {
			t.Errorf("%s getDialogs = %#08x, want %#08x", c.name, got, want)
		}
	}

	banned := clients[:3]
	for _, c := range banned {
		if err := s.SetChannelBan(ctx, public.ID, creator.ID, c.user.ID, nil, true); err != nil {
			t.Fatalf("%s ban: %v", c.name, err)
		}
	}
	for _, c := range append(outsider, banned...) {
		wrongHash := channel(c, public.ID)
		wrongHash.AccessHash++
		for name, in := range map[string]*tg.InputChannel{
			"private channel":   channel(c, private.ID),
			"wrong access hash": wrongHash,
			"unknown channel":   channel(c, 999999),
		} {
			if got := refusal(c, join(c, in, true)); got != "PEER_ID_INVALID" {
				t.Errorf("%s join %s = %s, want PEER_ID_INVALID", c.name, name, got)
			}
		}
		if got := refusal(c, metrics(c, peer(c, public.ID))); got != "PEER_ID_INVALID" {
			t.Errorf("%s read metrics without membership = %s, want PEER_ID_INVALID", c.name, got)
		}
	}
	for _, c := range banned {
		if got := refusal(c, join(c, channel(c, public.ID), true)); got != "PEER_ID_INVALID" {
			t.Errorf("%s banned rejoin = %s, want PEER_ID_INVALID", c.name, got)
		}
	}

	// users.getFullUser answers each layer with the userFull it can read.
	viewer := user("+15551295307")
	for i, test := range []struct {
		layer int
		want  uint32
	}{
		{228, 0x06cbe645}, {231, 0x06cbe645},
		{232, 0xb90c2afd}, {233, 0xb90c2afd}, {234, 0xb90c2afd},
		{235, 0x12c774ad}, {236, 0x12c774ad}, {237, 0x12c774ad}, {10000, 0x12c774ad},
		{0, 0x06cbe645},
	} {
		c := connect("viewer", test.layer, viewer, byte(60+i))
		body := call(c, &tg.UsersGetFullUserRequest{ID: &tg.InputUserSelf{}})
		if got := binary.LittleEndian.Uint32(body); got != tg.UsersUserFullTypeID {
			t.Fatalf("layer %d getFullUser = %#08x (%x)", test.layer, got, body)
		}
		if got := binary.LittleEndian.Uint32(body[4:]); got != test.want {
			t.Errorf("layer %d userFull = %#08x, want %#08x", test.layer, got, test.want)
		}
	}
}
