// Copyright (c) Microsoft. All rights reserved.

package agent

import (
	"fmt"
	"reflect"
)

// propertyKey returns the additional-property key derived from T: the
// package-qualified name for named types, or the type's string form otherwise.
func propertyKey[T any]() string {
	t := reflect.TypeFor[T]()
	if t.Name() != "" && t.PkgPath() != "" {
		return t.PkgPath() + "." + t.Name()
	}
	return t.String()
}

// AddProperty stores value in properties under a key derived from T. It
// returns an error if a value for T is already present, leaving the existing
// value unchanged. properties must not be nil.
func AddProperty[T any](properties map[string]any, value T) error {
	if !TryAddProperty(properties, value) {
		return fmt.Errorf("agent: additional property for type %s already exists", propertyKey[T]())
	}
	return nil
}

// TryAddProperty stores value in properties under a key derived from T. It
// reports false, leaving the existing value unchanged, if a value for T is
// already present. properties must not be nil.
func TryAddProperty[T any](properties map[string]any, value T) bool {
	key := propertyKey[T]()
	if _, ok := properties[key]; ok {
		return false
	}
	properties[key] = value
	return true
}

// GetProperty returns the value stored in properties under the key derived
// from T. It reports false if the key is missing or holds a value that is not a T.
func GetProperty[T any](properties map[string]any) (T, bool) {
	v, ok := properties[propertyKey[T]()].(T)
	return v, ok
}

// HasProperty reports whether properties contains an entry under the key
// derived from T.
func HasProperty[T any](properties map[string]any) bool {
	_, ok := properties[propertyKey[T]()]
	return ok
}

// RemoveProperty deletes the entry under the key derived from T and reports
// whether it was present.
func RemoveProperty[T any](properties map[string]any) bool {
	key := propertyKey[T]()
	_, ok := properties[key]
	delete(properties, key)
	return ok
}
