package s3store

import (
	"fmt"
	"os"

	"go.kenn.io/kit/safefileio"
)

func createPrivateTemp(pattern string) (*os.File, error) {
	file, err := safefileio.CreatePrivateTemp("", pattern)
	if err != nil {
		return nil, fmt.Errorf("s3store: create private staging file: %w", err)
	}
	return file, nil
}
