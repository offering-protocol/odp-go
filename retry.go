package odp

import (
	"context"

	"github.com/offering-protocol/odp-go/internal/readretry"
)

// WithoutReadRetries disables automatic read retries for Agent and Directory operations
// using the returned context. Use context.WithTimeout to set a shorter operation deadline.
func WithoutReadRetries(ctx context.Context) context.Context {
	return readretry.Disabled(ctx)
}
