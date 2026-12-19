package mtproto

import (
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

func encodeDispatchTestBody(t *testing.T, message bin.Encoder) []byte {
	t.Helper()
	var body bin.Buffer
	if err := message.Encode(&body); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return body.Copy()
}

func dispatchTestContainer(t *testing.T, body []byte) *proto.MessageContainer {
	t.Helper()
	return &proto.MessageContainer{Messages: []proto.Message{{
		ID: 1 << 32, SeqNo: 1, Bytes: len(body), Body: body,
	}}}
}

func TestRequestBodyHasDeclaredLayerThroughGZIPContainers(t *testing.T) {
	layer := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
		Layer: 228, Query: &tg.HelpGetConfigRequest{},
	})
	innerContainer := encodeDispatchTestBody(t, dispatchTestContainer(t, layer))

	tests := []struct {
		name string
		body []byte
	}{
		{
			name: "gzip container",
			body: encodeDispatchTestBody(t, &proto.GZIP{Data: innerContainer}),
		},
		{
			name: "container gzip container",
			body: encodeDispatchTestBody(t, dispatchTestContainer(t,
				encodeDispatchTestBody(t, &proto.GZIP{Data: innerContainer}),
			)),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := &Request{Buf: &bin.Buffer{Buf: test.body}}
			if !requestBodyHasDeclaredLayer(req) {
				t.Fatal("request body did not report the nested invokeWithLayer")
			}
		})
	}
}
