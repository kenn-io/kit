//go:build !windows

package daemon

import "go.kenn.io/kit/atomicfile"

func runtimeRecordPermissions() atomicfile.Option {
	return atomicfile.WithPerm(0o644)
}
