package baseline

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Findings reads golangci-lint JSON before baseline exclusions. Other checks
// may supply the same fields with FromLinter set to external/<name>.
func Findings(data []byte, rules File) (File, error) {
	var report struct {
		Issues []struct {
			FromLinter  string
			Text        string
			SourceLines []string
			Pos         struct {
				Filename string
				Line     int
			}
			LineRange struct{ From int }
		}
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	if report.Issues == nil {
		return nil, errors.New("expected an Issues array in lint report")
	}
	current := File{}
	for _, issue := range report.Issues {
		id := issue.FromLinter
		if id == "" {
			return nil, errors.New("missing FromLinter in lint report")
		}
		message := issue.Text
		if _, ok := rules[id]; !ok {
			name, rest, found := strings.Cut(message, ": ")
			if _, ok := rules[id+"/"+name]; !found || !ok {
				continue
			}
			id += "/" + name
			message = rest
		}
		e := Entry{Path: filepath.ToSlash(issue.Pos.Filename), Text: message}
		if err := e.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		index := 0
		if issue.LineRange.From > 0 {
			index = issue.Pos.Line - issue.LineRange.From
		}
		if index >= 0 && index < len(issue.SourceLines) {
			e.Source = issue.SourceLines[index]
		}
		current[id] = append(current[id], e)
	}
	return current, nil
}
