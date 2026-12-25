package daemon

import "go.kenn.io/kit/atomicfile"

func runtimeRecordPermissions() atomicfile.Option {
	return atomicfile.WithPrivate()
}
