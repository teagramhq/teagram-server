// Package clientrun runs a gotd client so that a nil error means the callback
// ran and succeeded.
package clientrun

import (
	"context"
	"errors"
	"fmt"
)

// ErrCallbackNotRun reports a client that stopped without calling its callback.
var ErrCallbackNotRun = errors.New("client stopped before its callback ran")

// Client is the part of telegram.Client that Run needs.
type Client interface {
	Run(ctx context.Context, f func(ctx context.Context) error) error
}

// Run calls client.Run and fills the two cases where gotd returns nil although
// nothing succeeded: the client stopped before it was ready, or the callback
// failed after the client's context ended.
func Run(ctx context.Context, client Client, f func(ctx context.Context) error) error {
	ran := false
	var callbackErr error
	err := client.Run(ctx, func(ctx context.Context) error {
		ran = true
		callbackErr = f(ctx)
		return callbackErr
	})
	switch {
	case callbackErr != nil && !errors.Is(err, callbackErr):
		return errors.Join(callbackErr, err)
	case ran || err != nil:
		return err
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %w", ErrCallbackNotRun, ctx.Err())
	default:
		return ErrCallbackNotRun
	}
}
