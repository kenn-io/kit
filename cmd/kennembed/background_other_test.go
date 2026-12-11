//go:build !linux && !darwin && !windows

package main

import "testing"

func assertBackground(*testing.T) {}
