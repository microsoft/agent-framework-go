// Copyright (c) Microsoft. All rights reserved.

package checkpoint

import (
	"context"

	"github.com/microsoft/agent-framework-go/workflow"
)

// Store persists and retrieves workflow checkpoint data as values of type T.
// The framework serializes checkpoint state before calling the store, so
// implementations need not interpret it.
//
// Isolate tenants and sessions. Return only checkpoints the trusted application
// previously created for the requested tenant and session. Protect stored
// checkpoint bytes and indexes from tampering using integrity controls
// appropriate to the deployment.
//
// Checkpoint IDs are identifiers, not credentials or authorization tokens.
// Do not accept serialized checkpoints from clients. Instead, map authenticated
// opaque handles to server-owned checkpoints. See the package's [Security] section.
//
// [Security]: https://pkg.go.dev/github.com/microsoft/agent-framework-go/workflow/checkpoint#hdr-Security
type Store[T any] interface {
	// CreateCheckpoint persists a checkpoint and returns its identifying info.
	// parent is the info of the preceding checkpoint, if any.
	CreateCheckpoint(ctx context.Context, sessionID string, data T, parent *workflow.CheckpointInfo) (workflow.CheckpointInfo, error)

	// RetrieveCheckpoint loads previously saved checkpoint data.
	RetrieveCheckpoint(ctx context.Context, sessionID string, info workflow.CheckpointInfo) (T, error)

	// RetrieveIndex returns the ordered index of checkpoint identifiers for a
	// session. If withParent is non-nil only checkpoints whose parent matches
	// are returned.
	RetrieveIndex(ctx context.Context, sessionID string, withParent *workflow.CheckpointInfo) ([]workflow.CheckpointInfo, error)
}
