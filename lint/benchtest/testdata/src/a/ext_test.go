package a_test

import (
	"testing"
	. "time"
)

func TestExternalPackageAndDotImport(t *testing.T) {
	start := Now()
	if Since(start) > Second { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
}
