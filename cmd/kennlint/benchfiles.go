package main

import (
	"fmt"
	"io"
	"path/filepath"

	"go.kenn.io/kit/lint/benchfiles"
)

var (
	benchfileExts     = []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".rs", ".swift"}
	benchfileSkipDirs = []string{".git", ".worktrees", ".claude", ".t3", "node_modules", ".venv", "venv", "target", ".build", "vendor", "dist", "build", "__pycache__"}
)

func runBenchfiles(paths []string, stdout io.Writer) (int, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	return scanFiles(paths, benchfileExts, benchfileSkipDirs, func(path string, src []byte) (int, error) {
		if benchfiles.Classify(path) == benchfiles.LangNone {
			return 0, nil
		}
		findings, err := benchfiles.Scan(path, src)
		if err != nil {
			return 0, err
		}
		slashPath := filepath.ToSlash(path)
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s:%d: %s: %s\n", slashPath, f.Line, f.Rule, f.Message)
		}
		return len(findings), nil
	})
}
