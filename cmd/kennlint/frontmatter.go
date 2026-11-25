package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/consolewindow"
	gitenv "go.kenn.io/kit/git/env"
	"go.kenn.io/kit/pathresolve"
)

// trimmedText is a flag whose value, once set, is non-empty after trimming.
type trimmedText struct{ value string }

func (t *trimmedText) String() string { return t.value }
func (t *trimmedText) Set(s string) error {
	t.value = strings.TrimSpace(s)
	if t.value == "" {
		return errors.New("value must not be empty")
	}
	return nil
}

type frontmatterExcludes []string

func (e *frontmatterExcludes) String() string { return strings.Join(*e, ", ") }

func (e *frontmatterExcludes) Set(value string) error {
	for part := range strings.SplitSeq(value, "/") {
		if part != "**" {
			if _, err := path.Match(part, ""); err != nil {
				return fmt.Errorf("invalid exclude %q: %w", value, err)
			}
		}
	}
	*e = append(*e, value)
	return nil
}

// frontmatterGlob matches slash-separated paths; ** matches zero or more
// complete path components. Other components use path.Match syntax.
func frontmatterGlob(pattern, name string) bool {
	p, n := strings.Split(pattern, "/"), strings.Split(name, "/")
	var match func(int, int) bool
	match = func(i, j int) bool {
		if i == len(p) {
			return j == len(n)
		}
		if p[i] == "**" {
			return match(i+1, j) || (j < len(n) && match(i, j+1))
		}
		if j == len(n) {
			return false
		}
		ok, _ := path.Match(p[i], n[j]) // Patterns were validated by Set.
		return ok && match(i+1, j+1)
	}
	return match(0, 0)
}

func frontmatterGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := consolewindow.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitenv.StripInherited(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

type frontmatterBlock struct {
	doc     yaml.Node
	fields  map[string]*yaml.Node
	body    []byte
	newline string
}

var errFrontmatterMissing = errors.New("missing opening --- frontmatter delimiter")

func parseFrontmatter(src []byte) (*frontmatterBlock, error) {
	lines := bytes.SplitAfter(src, []byte("\n"))
	lineText := func(line []byte) string { return strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r") }
	if lineText(lines[0]) != "---" {
		return nil, errFrontmatterMissing
	}
	end := 1
	for end < len(lines) && lineText(lines[end]) != "---" {
		end++
	}
	if end == len(lines) {
		return nil, errors.New("missing closing --- frontmatter delimiter")
	}
	b := &frontmatterBlock{body: bytes.Join(lines[end+1:], nil), newline: "\n"}
	if bytes.HasSuffix(lines[0], []byte("\r\n")) {
		b.newline = "\r\n"
	}
	header := bytes.Join(lines[1:end], nil)
	dec := yaml.NewDecoder(bytes.NewReader(header))
	if err := dec.Decode(&b.doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("frontmatter must contain a single YAML mapping")
	}
	if len(b.doc.Content) != 1 || b.doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("frontmatter must be a YAML mapping")
	}
	// Decode the whole mapping to reject duplicate keys at every depth.
	var fields map[string]any
	if err := b.doc.Decode(&fields); err != nil {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}
	// Freeze alias uses as independent values before any fixer can mutate an
	// anchor or remove its defining field. Unknown extensions retain their values.
	materializeYAMLAliases(&b.doc)
	b.fields = make(map[string]*yaml.Node, len(fields))
	root := b.doc.Content[0]
	for i := 0; i < len(root.Content); i += 2 {
		if key := root.Content[i]; key.ShortTag() != "!!merge" {
			b.fields[key.Value] = resolveYAML(root.Content[i+1])
		}
	}
	// Decode includes inherited keys; retain their effective syntax nodes too.
	for key := range fields {
		if b.fields[key] == nil {
			b.fields[key] = mappingField(root, key)
		}
	}
	return b, nil
}

func isSkillFile(file string) bool {
	return path.Base(file) == "SKILL.md"
}

func frontmatterInSkillDirectory(file string, skillDirs map[string]struct{}) bool {
	for dir := path.Dir(file); dir != "."; dir = path.Dir(dir) {
		if _, ok := skillDirs[dir]; ok {
			return true
		}
	}
	return false
}

func frontmatterDate(n *yaml.Node) bool {
	if n == nil || n.Kind != yaml.ScalarNode || len(n.Value) != len(time.DateOnly) {
		return false
	}
	date, err := time.Parse(time.DateOnly, n.Value)
	return err == nil && date.Year() > 0
}

func (b *frontmatterBlock) problems() []string {
	var problems []string
	for _, key := range []string{"title", "description"} {
		if !validString(b.fields[key]) {
			problems = append(problems, key+" must be a non-empty string")
		}
	}
	n := b.fields["last_edited"]
	if n == nil || !frontmatterDate(n) || n.Tag != "!!timestamp" || n.Style != 0 {
		problems = append(problems, "last_edited must be a bare YYYY-MM-DD date")
	}
	return problems
}

func (b *frontmatterBlock) fix(date string) ([]byte, bool, error) {
	n := b.fields["last_edited"]
	switch {
	case n == nil:
		n = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!timestamp", Value: date}
		b.doc.Content[0].Content = append(b.doc.Content[0].Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "last_edited"}, n)
		b.fields["last_edited"] = n
	case frontmatterDate(n) && (n.Style == yaml.SingleQuotedStyle || n.Style == yaml.DoubleQuotedStyle):
		n.Tag, n.Style = "!!timestamp", 0
	default:
		return nil, false, nil
	}
	return b.encode()
}

func (b *frontmatterBlock) encode() ([]byte, bool, error) {
	var header bytes.Buffer
	enc := yaml.NewEncoder(&header)
	enc.SetIndent(2)
	if err := enc.Encode(&b.doc); err != nil {
		return nil, false, fmt.Errorf("encoding frontmatter: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, false, err
	}
	result := []byte("---" + b.newline + strings.ReplaceAll(header.String(), "\n", b.newline) + "---" + b.newline)
	result = append(result, b.body...)
	if _, err := parseFrontmatter(result); err != nil {
		return nil, false, fmt.Errorf("encoded frontmatter is invalid: %w", err)
	}
	return result, true, nil
}

// frontmatterTracked lists tracked Markdown files and the directories that
// hold a SKILL.md.
func frontmatterTracked(ctx context.Context, root string) ([]string, map[string]struct{}, error) {
	data, err := frontmatterGit(ctx, root, "ls-files", "-z", "--cached", "--deduplicate", "--", "*.md")
	if err != nil {
		return nil, nil, err
	}
	files := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	if len(files) == 1 && files[0] == "" {
		files = nil
	}
	skillDirs := make(map[string]struct{})
	for _, name := range files {
		if isSkillFile(name) {
			if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, nil, fmt.Errorf("%s: inspect skill boundary: %w", name, err)
			}
			skillDirs[path.Dir(name)] = struct{}{}
		}
	}
	return files, skillDirs, nil
}

func runFrontmatter(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	flags := flag.NewFlagSet("kennlint frontmatter", flag.ContinueOnError)
	flags.SetOutput(stderr)
	changed := flags.String("changed", "", "require metadata to change for meaningful edits since this ref")
	legacy := flags.Bool("legacy", false, "use the temporary last_edited profile")
	var by, description trimmedText
	flags.Var(&by, "by", "actor for missing generated.by")
	flags.Var(&description, "description", "description for one selected file")
	var rules frontmatterRules
	flags.Var(&rules, "type-rule", "path rule GLOB=TYPE (repeatable)")
	fix := flags.Bool("fix", false, "fill missing metadata where possible")
	excludes := frontmatterExcludes{
		"**/README.md", "**/AGENTS.md", "**/CLAUDE.md", "docs/releases/**",
		"**/CHANGELOG*.md", "**/changelog*.md",
		"**/release-notes.md", "**/RELEASE-NOTES.md", "**/release_notes.md", "**/RELEASE_NOTES.md",
		".github/**", "**/testdata/**", "vendor/**", "node_modules/**",
	}
	var managedSkills frontmatterExcludes
	flags.Var(&managedSkills, "managed-skill", "managed SKILL.md glob (repeatable)")
	var customExcludes frontmatterExcludes
	flags.Var(&customExcludes, "exclude", "additional repository-relative glob to skip; ** matches directories (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	if *legacy && len(managedSkills) > 0 {
		return 0, errors.New("-managed-skill cannot be used with -legacy")
	}
	indexExcludes := append(slices.Clone(excludes), customExcludes...)
	if *legacy {
		excludes = append(excludes, "**/SKILL.md")
	}
	excludes = append(excludes, customExcludes...)
	*by, *description = strings.TrimSpace(*by), strings.TrimSpace(*description)
	rootBytes, err := frontmatterGit(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return 0, err
	}
	root := strings.TrimSpace(string(rootBytes))
	selected, err := frontmatterPaths(root, flags.Args())
	if err != nil {
		return 0, err
	}
	files, skillDirs, err := frontmatterTracked(ctx, root)
	if err != nil {
		return 0, err
	}
	var targets []string
	var eligibleSkills, owners []string
	docCount := 0
	_, rootSkill := skillDirs["."]
	// With an opted-in root skill, a scoped change check treats descendants as
	// resources, including when the selected resource has already been removed.
	rootResources := rootSkill && *changed != "" && len(selected) != 0 && !slices.Contains(selected, ".") &&
		frontmatterSelected("SKILL.md", nil, excludes) &&
		slices.ContainsFunc(managedSkills, func(pattern string) bool { return frontmatterGlob(pattern, "SKILL.md") })

	for _, file := range files {
		if !frontmatterSelected(file, nil, excludes) {
			continue
		}
		skill := isSkillFile(file)
		inScope := frontmatterSelected(file, selected, nil)
		if !skill && !inScope {
			continue
		}
		if rootSkill && file != "SKILL.md" && (*fix || rootResources || len(selected) == 0 || slices.Contains(selected, ".") || skill) {
			continue // Root-bundle descendants are writable only as the listed root skill.
		}
		container := file
		if skill {
			container = path.Dir(file)
		}
		if frontmatterInSkillDirectory(container, skillDirs) {
			continue
		}
		// A symlinked SKILL.md is an import and is never checked or rewritten.
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(file)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("%s: inspect selected path: %w", file, err)
		}
		if info.Mode()&os.ModeSymlink != 0 && (skill || path.Base(file) == "index.md") {
			continue
		}
		if skill {
			eligibleSkills = append(eligibleSkills, file)
		}
		optedIn := skill && slices.ContainsFunc(managedSkills, func(pattern string) bool { return frontmatterGlob(pattern, file) })
		if (skill && !optedIn) || (!inScope && *changed == "") {
			continue
		}
		beyond, resolveErr := frontmatterResolvesBeyondBoundary(root, file, skillDirs, excludes, *legacy)
		if resolveErr != nil {
			return 0, resolveErr
		}
		if beyond {
			continue
		}
		if skill {
			owners = append(owners, file)
		}
		if inScope {
			if !skill {
				docCount++
			}
			targets = append(targets, file)
		}
	}
	for _, pattern := range managedSkills {
		if !slices.ContainsFunc(eligibleSkills, func(file string) bool { return frontmatterGlob(pattern, file) }) {
			return 0, fmt.Errorf("-managed-skill pattern %q matches no tracked SKILL.md", pattern)
		}
	}
	if rootSkill && len(targets) == 0 && !rootResources {
		return 0, errors.New("root SKILL.md makes document scope ambiguous: select ordinary document paths for read-only checks; -fix protects all root-bundle descendants")
	}
	if description.value != "" && docCount != 1 {
		return 0, errors.New("-description requires exactly one selected file")
	}
	total, fixed := 0, 0
	report := func(file string, problems []string) {
		for _, problem := range problems {
			fmt.Fprintf(stderr, "%s: %s\n", file, strings.ReplaceAll(problem, "\n", "; "))
			total++
		}
	}
	var checked []string
	reported := make(map[string]bool)
	for _, file := range targets {
		problems, didFix, err := checkFrontmatterFile(ctx, root, file, *fix, hasHead, *legacy, rules, by.value, description.value)
		if errors.Is(err, fs.ErrNotExist) {
			continue // A tracked file deleted in the working tree needs no metadata.
		}
		if err != nil {
			return total, fmt.Errorf("%s: %w", file, err)
		}
		checked = append(checked, file)
		if didFix {
			fixed++
		}
		report(file, problems)
		reported[file] = len(problems) > 0
	}
	for _, file := range files {
		if rootSkill || frontmatterHiddenPath(file) || path.Base(file) != "index.md" || frontmatterInSkillDirectory(file, skillDirs) || !frontmatterSelected(file, nil, indexExcludes) || !frontmatterIndexSelected(file, selected) {
			continue
		}
		updated, stale, err := refreshTrackedIndex(root, file, files, skillDirs, excludes)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			pageErr, ok := errors.AsType[*indexPageError](err)
			if !ok || !reported[pageErr.file] {
				report(file, []string{err.Error()})
			}
			continue
		}
		if !stale {
			continue
		}
		if *fix {
			if err := atomicfile.WriteFile(filepath.Join(root, filepath.FromSlash(file)), updated, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink()); err != nil {
				return total, err
			}
			fixed++
		} else {
			report(file, []string{"managed index is stale"})
		}
	}
	if *changed != "" {
		stale, err := frontmatterStaleDates(ctx, root, *changed, checked, owners, selected)
		if err != nil {
			return total, err
		}
		for _, s := range stale {
			if len(s.problems) != 0 {
				report(s.file, s.problems)
				continue
			}
			message := "content changed without a later generated.at; set generated.at to the edit time and generated.by to the actual editor"
			switch {
			case *legacy:
				message = "content changed without changing last_edited"
			case s.resource != "":
				message = "bundle file " + s.resource + " changed without a later metadata.generated.at; set metadata.generated.at to the edit time and metadata.generated.by to the actual editor"
			case isSkillFile(s.file):
				message = "content changed without a later metadata.generated.at; set metadata.generated.at to the edit time and metadata.generated.by to the actual editor"
			}
			report(s.file, []string{message})
		}
	}
	if total == 0 {
		fmt.Fprintf(stdout, "frontmatter: checked %d Markdown files (%d fixed)\n", len(checked), fixed)
	}
	return total, nil
}

// frontmatterResolvesBeyondBoundary reports whether file, once every symlink in
// its path (a linked ancestor directory as much as a linked final element) is
// followed, lands outside the repository, in an imported skill or skill
// bundle, or on an excluded path. Such a document, and any SKILL.md reached
// through an alias, is never read or rewritten through its alias; an eligible
// in-repository document alias stays supported.
func frontmatterResolvesBeyondBoundary(root, file string, skillDirs map[string]struct{}, excludes []string, legacy bool) (bool, error) {
	resolved, err := pathresolve.EvalSymlinks(filepath.Join(root, filepath.FromSlash(file)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s: resolve symlink: %w", file, err)
	}
	resolvedRoot, err := pathresolve.EvalSymlinks(root)
	if err != nil {
		return false, fmt.Errorf("resolve repository root: %w", err)
	}
	rel, relErr := filepath.Rel(resolvedRoot, resolved)
	inside := relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	target := filepath.ToSlash(rel)
	if !legacy && target != file && (path.Base(target) == "log.md" || path.Base(target) == "index.md") {
		return true, nil // Reserved documents are only handled under their own names.
	}
	container := target
	if isSkillFile(target) {
		container = path.Dir(target) // A directly owned SKILL.md sits in its own bundle.
	}
	return !inside || (isSkillFile(target) && target != file) || frontmatterInSkillDirectory(container, skillDirs) || !frontmatterSelected(target, nil, excludes), nil
}

func frontmatterPaths(root string, args []string) ([]string, error) {
	var selected []string
	for _, arg := range args {
		abs, err := filepath.Abs(arg)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("path %q is outside the repository", arg)
		}
		selected = append(selected, filepath.ToSlash(rel))
	}
	return selected, nil
}

// A selected path can change any managed index above it, including when the
// selected file was removed. Selecting a directory also selects indexes below it.
func frontmatterIndexSelected(file string, selected []string) bool {
	if len(selected) == 0 {
		return true
	}
	dir := path.Dir(file)
	return slices.ContainsFunc(selected, func(p string) bool {
		return p == "." || dir == "." || p == dir || strings.HasPrefix(p, dir+"/") || strings.HasPrefix(file, p+"/")
	})
}

func frontmatterSelected(file string, selected []string, excludes []string) bool {
	if slices.ContainsFunc(excludes, func(pattern string) bool { return frontmatterGlob(pattern, file) }) {
		return false
	}
	return len(selected) == 0 || slices.ContainsFunc(selected, func(p string) bool {
		return p == "." || file == p || strings.HasPrefix(file, p+"/")
	})
}

func checkFrontmatterFile(ctx context.Context, root, file string, fix, hasHead, legacy bool, rules frontmatterRules, by, description string) ([]string, bool, error) {
	full := filepath.Join(root, filepath.FromSlash(file))
	src, err := os.ReadFile(full)
	if err != nil {
		return nil, false, err
	}
	if !legacy {
		switch path.Base(file) {
		case "log.md":
			if bytes.HasPrefix(src, []byte("---\n")) || bytes.HasPrefix(src, []byte("---\r\n")) {
				return []string{"log.md must not have frontmatter"}, false, nil
			}
			return nil, false, nil
		case "index.md":
			// Reserved indexes are not concepts. A bundle root may carry metadata;
			// validation and index regeneration leave it untouched.
			_, err := parseFrontmatter(src)
			if err != nil && !errors.Is(err, errFrontmatterMissing) {
				return []string{err.Error()}, false, nil
			}
			return nil, false, nil
		}
	}
	b, err := parseFrontmatter(src)
	skill := isSkillFile(file)
	if !skill && fix && errors.Is(err, errFrontmatterMissing) {
		b, err = parseFrontmatter(frontmatterScaffold(src))
		if err == nil {
			b.doc.Content[0].Style = 0
		}
		return nil, false, nil
	case "index.md":
		// Reserved indexes are not concepts; any metadata only has to parse.
		_, err := okf.Parse(src)
		if err != nil && !errors.Is(err, okf.ErrNoFrontmatter) {
			return []string{err.Error()}, false, nil
		}
		return nil, false, nil
	}
	b, err := okf.Parse(src)
	if fix && errors.Is(err, okf.ErrNoFrontmatter) {
		b, err = okf.New(src), nil
	}
	if err != nil {
		return []string{err.Error()}, false, nil //nolint:nilerr // Count invalid metadata as a finding so scanning continues.
	}
	if !legacy {
		var changed bool
		var notes map[string]string
		var problems []string
		if skill {
			if fix {
				changed, notes = b.fixSkill(by)
			}
			problems = b.skillProblems()
		} else {
			if fix {
				changed, notes = b.fixOKF(file, rules, by, description)
			}
			problems = b.okfProblems()
		}
		problems = frontmatterFixProblems(problems, notes)
		if !changed {
			return problems, false, nil
		}
		updated, _, err := b.encode()
		if err == nil {
			err = atomicfile.WriteFile(full, updated, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink())
		}
		return problems, err == nil, err
	}
	if !fix {
		return b.problems(), false, nil
	}
	updated, err := b.Marshal()
	if err != nil {
		return nil, false, err
	}
	// A Markdown symlink is fixed like any path: the file it names changes and
	// the link stays.
	if err := atomicfile.WriteFile(full, updated, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink()); err != nil {
		return nil, false, err
	}
	return problems, true, nil
}

// Fixer guidance replaces the generic finding for the same field.
func frontmatterFixProblems(problems []string, notes map[string]string) []string {
	for i, problem := range problems {
		if note, ok := notes[strings.Fields(problem)[0]]; ok {
			problems[i] = note
		}
	}
	return problems
}

// frontmatterStale names a file whose timestamp missed a meaningful edit. For
// a managed skill, resource names the first changed bundle file when SKILL.md
// itself changed only cosmetically.
type frontmatterStale struct {
	file, resource string
	problems       []string
}

// frontmatterStaleDates returns the files whose content differs from the merge
// base with ref while the profile timestamp still matches. A managed skill also
// counts as changed when any tracked file it owns changed. It runs after
// -fix so a fix that restores the base content does not count as an edit, and
// it lets Git apply attributes and line-ending rules so CRLF checkouts are not
// edits.
func frontmatterStaleDates(ctx context.Context, root, ref string, files, owners, selected []string) ([]frontmatterStale, error) {
	baseBytes, err := frontmatterGit(ctx, root, "merge-base", "HEAD", ref)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSpace(string(baseBytes))
	changes, err := frontmatterChanges(ctx, root, base)
	if err != nil {
		return nil, err
	}
	// Determine ownership from the opted-in skills, independently of path
	// selection. Only selected changes can pull an unselected owner into the
	// timestamp check. They do not become document targets or fixer targets.
	managed := make(map[string]struct{}, len(owners))
	for _, owner := range owners {
		managed[path.Dir(owner)] = struct{}{}
	}
	direct := make(map[string]bool, len(files))
	for _, file := range files {
		direct[file] = true
	}
	selectedChanges := make(map[string]string)
	inferred := make(map[string]bool)
	if len(selected) != 0 && len(owners) != 0 {
		for file, status := range changes {
			if !frontmatterSelected(file, selected, nil) {
				continue
			}
			selectedChanges[file] = status
			for dir := path.Dir(file); ; dir = path.Dir(dir) {
				if _, ok := managed[dir]; ok {
					owner := path.Join(dir, "SKILL.md")
					if file != owner {
						inferred[owner] = true
					}
					break
				}
				if dir == "." {
					break
				}
			}
		}
	}
	var stale []frontmatterStale
	for _, file := range files {
		if path.Base(file) == "index.md" || path.Base(file) == "log.md" {
			continue // Reserved files are never concepts, even with extension metadata.
		}
		skill := !legacy && isSkillFile(file)
		status := changes[file]
		if status == "A" || (status != "M" && !skill) {
			continue // New files carry their first timestamp; untouched documents need none.
		}
		previous, err := frontmatterGit(ctx, root, "cat-file", "blob", base+":"+file)
		if err != nil {
			return nil, err
		}
		current, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return nil, err
		}
		before, errBefore := okf.Parse(previous)
		after, errAfter := okf.Parse(current)
		if errBefore != nil || errAfter != nil {
			continue // Missing or invalid metadata is reported, or was adopted in this change.
		}
		if legacy {
			if b, a := before.fields["last_edited"], after.fields["last_edited"]; status == "M" && b != nil && a != nil && b.Value == a.Value {
				stale = append(stale, frontmatterStale{file: file})
			}
			continue
		}
		bg, ag := before.fields["generated"], after.fields["generated"]
		if skill {
			bg, ag = mappingField(before.fields["metadata"], "generated"), mappingField(after.fields["metadata"], "generated")
		}
		beforeTime, validBefore := parseTimestamp(mappingField(bg, "at"))
		afterTime, validAfter := parseTimestamp(mappingField(ag, "at"))
		if !validBefore || !validAfter || afterTime.After(beforeTime) {
			continue
		}
		if status == "M" {
			meaningful, err := profileMeaningful(before, after, skill)
			if err != nil {
				return nil, fmt.Errorf("comparing %s: %w", file, err)
			}
			if meaningful {
				stale = append(stale, frontmatterStale{file: file})
				continue
			}
		}
		if skill {
			resource, err := frontmatterBundleChange(ctx, root, base, path.Dir(file), changes, managed)
			if err != nil {
				return nil, err
			}
			if resource != "" {
				stale = append(stale, frontmatterStale{file: file, resource: resource})
			}
		}
	}
	for _, owner := range owners {
		if !inferred[owner] || direct[owner] || changes[owner] == "A" {
			continue
		}
		finding, err := frontmatterIndirectSkill(ctx, root, base, owner, selectedChanges, managed)
		if err != nil {
			return nil, err
		}
		if finding != nil {
			stale = append(stale, *finding)
		}
	}
	return stale, nil
}

// Check only the provenance of an indirectly selected skill. The owner is
// never fixed, and first-time provenance adoption has no timestamp to advance.
func frontmatterIndirectSkill(ctx context.Context, root, base, owner string, changes map[string]string, managed map[string]struct{}) (*frontmatterStale, error) {
	resource, err := frontmatterBundleChange(ctx, root, base, path.Dir(owner), changes, managed)
	if err != nil || resource == "" {
		return nil, err
	}
	previous, err := frontmatterGit(ctx, root, "cat-file", "blob", base+":"+owner)
	if err != nil {
		return nil, err
	}
	before, err := okf.Parse(previous)
	if err != nil {
		return nil, nil //nolint:nilerr // A skill adopting provenance has no prior timestamp.
	}
	beforeTime, validBefore := okf.Timestamp(before.Field("metadata", "generated", "at"))
	if !validBefore {
		return nil, nil
	}
	current, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(owner)))
	if err != nil {
		return nil, err
	}
	finding := &frontmatterStale{file: owner, resource: resource}
	after, err := okf.Parse(current)
	if err != nil {
		finding.problems = []string{fmt.Sprintf("bundle file %s changed, but skill metadata cannot be read: %v", resource, err)}
		return finding, nil
	}
	if problems := generatedProblems(after.Field("metadata", "generated"), "metadata.generated"); len(problems) != 0 {
		finding.problems = problems
		return finding, nil
	}
	if afterTime, ok := okf.Timestamp(after.Field("metadata", "generated", "at")); ok && afterTime.After(beforeTime) {
		return nil, nil
	}
	return finding, nil
}

// frontmatterChanges maps each tracked path that differs from base to its
// one-letter status. A modification with no changed lines, such as setting
// the executable bit, is omitted; binary changes stay listed.
func frontmatterChanges(ctx context.Context, root, base string) (map[string]string, error) {
	statuses, err := frontmatterGit(ctx, root, "diff", "--name-status", "-z", "--no-renames", base)
	if err != nil {
		return nil, err
	}
	numstat, err := frontmatterGit(ctx, root, "diff", "--numstat", "-z", "--no-renames", "--diff-filter=M", base)
	if err != nil {
		return nil, err
	}
	changes := make(map[string]string)
	fields := strings.Split(strings.TrimSuffix(string(statuses), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		changes[fields[i+1]] = fields[i][:1]
	}
	for record := range strings.SplitSeq(string(numstat), "\x00") {
		added, rest, _ := strings.Cut(record, "\t")
		deleted, name, _ := strings.Cut(rest, "\t")
		if added == "0" && deleted == "0" {
			delete(changes, name)
		}
	}
	return changes, nil
}

// frontmatterBundleChange returns the first tracked file owned by the managed
// skill in dir, other than its SKILL.md, whose change is
// meaningful: any addition, deletion, type change or byte change, except that
// Markdown edits must change the rendered content.
func frontmatterBundleChange(ctx context.Context, root, base, dir string, changes map[string]string, managed map[string]struct{}) (string, error) {
	var names []string
	for name := range changes {
		if dir != "." && !strings.HasPrefix(name, dir+"/") || name == path.Join(dir, "SKILL.md") {
			continue
		}
		if frontmatterNestedSkill(name, dir, managed) {
			continue // A managed nested skill owns its subtree and its own provenance.
		}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if changes[name] != "M" || !strings.EqualFold(path.Ext(name), ".md") {
			return name, nil
		}
		full := filepath.Join(root, filepath.FromSlash(name))
		if info, err := os.Lstat(full); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return name, nil //nolint:nilerr // A retargeted link or unreadable change still counts as an edit.
		}
		previous, err := frontmatterGit(ctx, root, "cat-file", "blob", base+":"+name)
		if err != nil {
			return "", err
		}
		current, err := os.ReadFile(full)
		if err != nil {
			return "", err
		}
		if canonicalHTML(previous) != canonicalHTML(current) {
			return name, nil
		}
	}
	return "", nil
}

// frontmatterNestedSkill reports whether name lies in a managed skill
// directory strictly below dir.
func frontmatterNestedSkill(name, dir string, managed map[string]struct{}) bool {
	for d := path.Dir(name); d != dir && d != "."; d = path.Dir(d) {
		if _, ok := managed[d]; ok {
			return true
		}
	}
	return false
}

func frontmatterScaffold(src []byte) []byte {
	newline := "\n"
	if i := bytes.IndexByte(src, '\n'); i > 0 && src[i-1] == '\r' {
		newline = "\r\n"
	}
	return append([]byte("---"+newline+"{}"+newline+"---"+newline), src...)
}

// frontmatterExcludedTarget applies the same exclusions to a document alias's
// resolved target. External skill imports are protected before containment checks;
// repository-relative bundle and custom exclusions apply only inside the repo.
func frontmatterExcludedTarget(root, file string, skillDirs map[string]struct{}, excludes []string) (bool, error) {
	full := filepath.Join(root, filepath.FromSlash(file))
	info, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}
	resolved, err := pathresolve.EvalSymlinks(full)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s: resolve symlink: %w", file, err)
	}
	if isSkillFile(filepath.ToSlash(resolved)) {
		return true, nil
	}
	resolvedRoot, err := pathresolve.EvalSymlinks(root)
	if err != nil {
		return false, fmt.Errorf("resolve repository root: %w", err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil {
		return false, nil //nolint:nilerr // A target on another volume is external, so repository exclusions do not apply.
	}
	reserved := (path.Base(file) == "index.md" || base == "index.md" || base == "log.md" || isSkillFile(target)) && target != file
	return !inside || frontmatterHiddenPath(target) || frontmatterInSkillDirectory(container, skillDirs) || !frontmatterSelected(target, nil, excludes) || reserved, nil
}
