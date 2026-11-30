//go:build !windows

package agentsetup

import "io"

func setConsentInputMode(io.Reader) error { return nil }
