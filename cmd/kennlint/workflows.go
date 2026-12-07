package main

import (
	"fmt"
	"io"
	"path/filepath"

	"go.kenn.io/kit/lint/workflow"
	"go.kenn.io/kit/lint/workflowretry"
)

func runWorkflows(paths []string, stdout io.Writer) (int, error) {
	if len(paths) == 0 {
		paths = []string{".github"}
	}
	return scanFiles(paths, []string{".yml", ".yaml"}, defaultSkipDirs, func(path string, src []byte) (int, error) {
		workflowFindings, err := workflow.Scan(src)
		if err != nil {
			return 0, err
		}
		slashPath := filepath.ToSlash(path)
		for _, f := range workflowFindings {
			fmt.Fprintf(stdout, "%s:%d:%d: %s\n", slashPath, f.Line, f.Column, f.Message)
		}
		retryFindings, err := workflowretry.Scan(src)
		if err != nil {
			return len(workflowFindings), err
		}
		for _, f := range retryFindings {
			fmt.Fprintf(stdout, "%s:%d:%d: job %s, step %s: %s\n", slashPath, f.Line, f.Column, f.Job, f.Step, f.Message)
		}
		return len(workflowFindings) + len(retryFindings), nil
	})
}
