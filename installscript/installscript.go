// Package installscript renders an app's install.sh and install.ps1 from shared
// templates and a YAML settings file. Settings go into the scripts unescaped, so
// render only settings you trust.
package installscript

import (
	"bytes"
	_ "embed"
	"errors"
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
	Name          string // Program name. In capitals, it prefixes variables users set, such as <NAME>_INSTALL_DIR and <NAME>_NO_MODIFY_PATH. The program must exit 0 when run with --help, or the installers refuse it.
	Repo          string // GitHub repository, as owner/repository.
	URL           string // Address that serves install.sh and install.ps1, without a trailing slash.
	NextSteps     string `yaml:"next_steps"`     // Text printed as written after an install.
	FailureHint   string `yaml:"failure_hint"`   // Another way to install, printed when install.sh fails.
	PinnedRelease bool   `yaml:"pinned_release"` // Honor <NAME>_VERSION and <NAME>_RELEASE_BASE_URL, and require vX.Y.Z release tags.
	ArchiveExtras bool   `yaml:"archive_extras"` // Allow archives that also hold both LICENSE and NOTICE.
	Unix          struct {
		Checksum     string // required (default), skippable (skip only when <NAME>_SKIP_CHECKSUM=1), optional (warn when it can't be checked), or none.
		UserOnly     bool   `yaml:"user_only"` // Default to ~/.local/bin and never use sudo.
		GitBash      bool   `yaml:"git_bash"`  // Install the Windows release under Git Bash, MSYS2, and Cygwin.
		Arm          bool   // Allow 32-bit ARM.
		Verify       string // sh commands that check $program; return nonzero to reject it.
		Fallback     string // sh commands that install another way when the release can't be installed, unless it failed a check or won't run; set install_dir to the folder used.
		AfterUpgrade string `yaml:"after_upgrade"` // Advice printed when a program of this name is running after an install.
	}
	Windows struct {
		SkipChecksum      bool   `yaml:"skip_checksum"`       // Honor <NAME>_SKIP_CHECKSUM.
		AnyValueSwitches  bool   `yaml:"any_value_switches"`  // Treat any non-empty <NAME>_NO_MODIFY_PATH or <NAME>_SKIP_CHECKSUM as enabled.
		Arm64Emulation    bool   `yaml:"arm64_emulation"`     // Install the amd64 build on ARM when the arm64 build probe fails.
		LocalAppData      bool   `yaml:"local_app_data"`      // Default to %LOCALAPPDATA%\Programs\<name>\bin instead of ~\.<name>\bin.
		CleanShortBackups bool   `yaml:"clean_short_backups"` // Stage as .<name>-<8 hex digits> and clean up matching .old backups.
		Verify            string // PowerShell commands that check $source; throw to reject it.
		AfterUpgrade      string `yaml:"after_upgrade"` // Advice printed when the old program is still running.
	}
}

var validName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (s settings) Prefix() string { return strings.ToUpper(s.Name) }

// Render returns install.sh and install.ps1, with LF line endings, for one YAML settings
// document. An unknown setting is an error.
func Render(data []byte) (unix, windows []byte, err error) {
	var s settings
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, nil, err
	}
	if !errors.Is(dec.Decode(new(yaml.Node)), io.EOF) {
		return nil, nil, errors.New("settings must be a single YAML document")
	}
	if s.Name == "" || s.Repo == "" || strings.TrimSpace(s.URL) == "" {
		return nil, nil, errors.New("name, repo, and url are required")
	}
	if !validName.MatchString(s.Name) {
		return nil, nil, errors.New("name must be a valid shell variable name")
	}
	render := func(name, source string, quotes *strings.Replacer) ([]byte, error) {
		lines := func(text string) []string {
			text = strings.ReplaceAll(text, "\r\n", "\n")
			return strings.Split(quotes.Replace(text), "\n")
		}
		tmpl, err := template.New(name).Funcs(template.FuncMap{"lines": lines}).Parse(source)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, s); err != nil {
			return nil, err
		}
		return bytes.ReplaceAll(buf.Bytes(), []byte("\r\n"), []byte("\n")), nil
	}
	unix, err = render("install.sh", shell, strings.NewReplacer("'", `'\''`))
	if err != nil {
		return nil, nil, err
	}
	windows, err = render("install.ps1", powershell, strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛"))
	return unix, windows, err
}
