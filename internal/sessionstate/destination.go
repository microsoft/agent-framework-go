// Copyright (c) Microsoft. All rights reserved.

// Package sessionstate shares session read behavior with framework providers.
package sessionstate

// StrictDestination asks Session.Get to report an unreadable value as an error.
// Providers use this when treating a failed read as a missing key would cause
// them to overwrite persisted state. Value must be a non-nil pointer.
type StrictDestination struct {
	Value any
}
