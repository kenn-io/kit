// Package a contains release-bound shims.
package a

// compat:until=v1.9.0 // want "remove the shim or move its version forward with a reason"
type old[T any] struct{ value T }

// compat:until=1.10.0 // want "remove the shim or move its version forward with a reason"
type alias = old[int]

// compat:until=v1.10.0-rc.1 // want "remove the shim or move its version forward with a reason"
func (old[T]) previous() {}

// compat:until=next // want "invalid compat:until marker"
func malformed() {}

// compat:until= // want "invalid compat:until marker"
func missing() {}

// compat:until=v1.11.0 still needed for file import.
func future() {}

// compat:until=v2.0.0-alpha.1
func prerelease() {}

// Documentation mentions compat:until=v1.0.0 as an example.
const example = "// compat:until=v1.0.0"

/* compat:until=v1.0.0 */
var unaffected = old[int].previous
