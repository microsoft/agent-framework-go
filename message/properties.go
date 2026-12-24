// Copyright (c) Microsoft. All rights reserved.

package message

import (
	"fmt"
	"reflect"
)

// PropertyKey returns the additional-properties key used by [AddProperty],
// [TryAddProperty], [GetProperty], [HasProperty], and [RemoveProperty] for T.
//
// Named types use their package path and name; other types use their
// [reflect.Type] string.
func PropertyKey[T any]() string {
	t := reflect.TypeFor[T]()
	if t.Name() != "" && t.PkgPath() != "" {
		return t.PkgPath() + "." + t.Name()
	}
	return t.String()
}

// AddProperty stores value in properties under [PropertyKey] for T.
// It returns an error if the key is already present.
// properties must not be nil.
func AddProperty[T any](properties map[string]any, value T) error {
	key := PropertyKey[T]()
	if _, ok := properties[key]; ok {
		return fmt.Errorf("message: additional property %q already exists", key)
	}
	properties[key] = value
	return nil
}

// TryAddProperty stores value in properties under [PropertyKey] for T unless
// the key is already present. It reports whether the value was stored.
// properties must not be nil.
func TryAddProperty[T any](properties map[string]any, value T) bool {
	key := PropertyKey[T]()
	if _, ok := properties[key]; ok {
		return false
	}
	properties[key] = value
	return true
}

// GetProperty returns the value stored under [PropertyKey] for T.
// It reports false if the key is absent or the stored value is not a T.
func GetProperty[T any](properties map[string]any) (T, bool) {
	v, ok := properties[PropertyKey[T]()].(T)
	return v, ok
}

// HasProperty reports whether properties contains the [PropertyKey] for T.
func HasProperty[T any](properties map[string]any) bool {
	_, ok := properties[PropertyKey[T]()]
	return ok
}

// RemoveProperty deletes the [PropertyKey] for T from properties and reports
// whether it was present.
func RemoveProperty[T any](properties map[string]any) bool {
	key := PropertyKey[T]()
	_, ok := properties[key]
	delete(properties, key)
	return ok
}
