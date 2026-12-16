package api_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestStoreReadRPCErrorReturnsFloodWaitForStatusSnapshotRetry(t *testing.T) {
	err := api.StoreReadRPCErrorForTest(fmt.Errorf("search contacts: %w", store.ErrUserStatusSnapshotRetry))
	var rpc *tgerr.Error
	if !errors.As(err, &rpc) {
		t.Fatalf("store read error = %v, want an RPC FloodWait error", err)
	}
	if rpc.Code != 420 || rpc.Message != "FLOOD_WAIT_1" {
		t.Fatalf("store read RPC error = %d %q, want 420 FLOOD_WAIT_1", rpc.Code, rpc.Message)
	}
}
