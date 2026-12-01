// Copyright (c) Microsoft. All rights reserved.

// Package checkpoint provides checkpoint storage and management for workflow
// runs, enabling restartability and time-travel resume. It includes an
// in-memory manager and a filesystem-backed JSON store.
//
// # Security
//
// Checkpoint storage is a trusted data source and part of the application's
// trusted computing base. Keep built-in and custom stores private: authenticate
// callers and restrict reads and writes to authorized users and services.
//
// Never restore a checkpoint if its source is untrusted or its contents may
// have been tampered with. A tampered checkpoint can cause a workflow to take
// unauthorized actions, including running tools.
package checkpoint
