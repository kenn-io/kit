//go:build unix && !linux

package safefileio

func hiddenHomeParents() hiddenOwner { return refuseHiddenOwner }
