// Package installscript renders standalone release installers from trusted YAML.
package installscript

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

//go:embed install.sh.tmpl
var shell string

//go:embed install.ps1.tmpl
var powershell string

type settings struct {
	Name          string // Executable basename and environment variable prefix.
	Repo          string // GitHub owner/repository.
	URL           string // Website serving install.sh and install.ps1.
	NextSteps     string `yaml:"next_steps"`     // Literal instructions printed on success.
	FailureHint   string `yaml:"failure_hint"`   // Alternative installation instructions.
	PinnedRelease bool   `yaml:"pinned_release"` // Accept VERSION and RELEASE_BASE_URL overrides; require vX.Y.Z.
	ArchiveExtras bool   `yaml:"archive_extras"` // Also allow LICENSE and NOTICE together.
	Unix          struct {
		Checksum string // required (default), skippable via SKIP_CHECKSUM, optional when unavailable, or none.
		UserOnly bool   `yaml:"user_only"` // Default to ~/.local/bin and never elevate.
		GitBash  bool   `yaml:"git_bash"`  // Support Windows zip releases.
		Arm      bool   // Support 32-bit ARM.
		Verify   string // Shell function body checking the extracted program.
		Fallback string // Shell function body installing from source after a release failure.
	}
	Windows struct {
		SkipChecksum   bool   `yaml:"skip_checksum"`   // Honor SKIP_CHECKSUM.
		Arm64Emulation bool   `yaml:"arm64_emulation"` // Try amd64 when no native ARM build exists.
		LocalAppData   bool   `yaml:"local_app_data"`  // Prefer LocalAppData/Programs over the home directory.
		Verify         string // PowerShell statements checking the extracted program.
		AfterUpgrade   string `yaml:"after_upgrade"` // Advice when the old executable is locked.
	}
}

func (s settings) Prefix() string { return strings.ToUpper(s.Name) }

// Render returns LF-terminated sh and PowerShell installers for one settings document.
func Render(data []byte) (unix, windows []byte, err error) {
	var s settings
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, nil, err
	}
	if !errors.Is(dec.Decode(new(yaml.Node)), io.EOF) {
		return nil, nil, errors.New("expected one settings document")
	}
	if !regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`).MatchString(s.Name) || !regexp.MustCompile(`^[\w.-]+/[\w.-]+$`).MatchString(s.Repo) {
		return nil, nil, errors.New("expected a program name and owner/repository")
	}
	switch s.Unix.Checksum {
	case "", "required", "skippable", "optional", "none":
	default:
		return nil, nil, fmt.Errorf("unknown unix.checksum %q", s.Unix.Checksum)
	}
	render := func(name, source string) ([]byte, error) {
		tmpl, err := template.New(name).Parse(source)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, s); err != nil {
			return nil, err
		}
		return bytes.ReplaceAll(buf.Bytes(), []byte("\r\n"), []byte("\n")), nil
	}
	unix, err = render("install.sh", shell)
	if err != nil {
		return nil, nil, err
	}
	windows, err = render("install.ps1", powershell)
	return unix, windows, err
}
