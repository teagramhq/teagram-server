package mtproto

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
)

func TestFirstClientMsgIDLogsMalformedContainerAndFallsBack(t *testing.T) {
	var body bin.Buffer
	body.PutID(proto.MessageContainerTypeID)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	const frameMsgID = int64(123456789)

	if got := firstClientMsgID(log, frameMsgID, body.Raw()); got != frameMsgID {
		t.Fatalf("firstClientMsgID = %d, want frame msg_id %d", got, frameMsgID)
	}
	if output := logs.String(); !strings.Contains(output, "WARN") || !strings.Contains(output, "msg_id=123456789") {
		t.Fatalf("malformed container log = %q, want warn with frame msg_id", output)
	}
}
