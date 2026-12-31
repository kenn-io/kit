package managedworktree

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitremote "go.kenn.io/kit/git/remote"
)

// ChangeRequestErrorKind classifies failures callers commonly present
// differently from local worktree errors.
type ChangeRequestErrorKind string

const (
	ChangeRequestAuthentication   ChangeRequestErrorKind = "authentication"
	ChangeRequestNetwork          ChangeRequestErrorKind = "network"
	ChangeRequestInaccessibleHead ChangeRequestErrorKind = "inaccessible_head"
	ChangeRequestHeadChanged      ChangeRequestErrorKind = "head_changed"
	// ChangeRequestUnsupportedGit is retained for callers that map older Kit
	// errors. The trusted-repository lifecycle does not impose a Git version
	// policy.
	ChangeRequestUnsupportedGit ChangeRequestErrorKind = "unsupported_git"
)

// ChangeRequestError describes a merge-request fetch or verification failure.
type ChangeRequestError struct {
	Kind    ChangeRequestErrorKind
	Message string
	Cause   error
}

func (e *ChangeRequestError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Kind)
}

func (e *ChangeRequestError) Unwrap() error { return e.Cause }

// MergeRequestWorktreeOptions parameterizes CreateWorktreeFromMergeRequest.
// ProjectRoot, Branch, and Number are required. HeadBranch and
// HeadRepoCloneURL come from the synced merge-request metadata;
// ProjectRepoIdentity is the CloneURLIdentity-normalized identity of the
// project's own repository, used to recognize same-repo merge requests.
type MergeRequestWorktreeOptions struct {
	// TrustedMergeDrivers names merge drivers that isolated checkouts may execute.
	// Names match exactly, including case. An empty list keeps every custom
	// merge driver disabled. This also permits repository-controlled attributes
	// to select these drivers: only allow programs safe on untrusted content.
	// The caller must source this policy from trusted configuration, never the
	// fetched tree. Filter and diff drivers remain disabled, even by these names.
	// This affects newly created worktrees only; it does not restore drivers in
	// an existing isolated worktree. Ordinary trusted checkout is unaffected.
	TrustedMergeDrivers []string
	// Mode defaults to creating a new branch. Import never trusts the fetched tree.
	Mode           CheckoutMode
	NoCheckout     bool
	Upstream       UpstreamPolicy
	FailureCleanup FailureCleanup
	ProjectRoot    string
	// ProjectRemote names the trusted project remote used for branch and
	// provider request-ref fetches. It defaults to "origin".
	ProjectRemote string
	Branch        string
	Path          string
	BaseDir       string
	// SetupScript is an explicitly configured, caller-trusted script. It runs
	// after the untrusted request tree is materialized; callers must sandbox
	// it if the script evaluates or executes content from that tree. It must
	// already exist as a regular file outside the worktree destination.
	SetupScript           string
	WorktreeName          string
	HookEnvironmentPrefix string
	Runner                gitcmd.Runner
	RunGit                GitRunner
	RunHook               HookRunner

	Number     int
	HeadBranch string
	// HeadRepoCloneURL must not contain HTTP credentials, passwords, query
	// parameters, or fragments. Supply transport authentication through the
	// configured runner instead.
	HeadRepoCloneURL string
	// ExpectedHeadSHA, when set, must match the fetched request head before
	// any worktree or local branch is created.
	ExpectedHeadSHA string
	// ProjectRepoIdentity is normally a CloneURLIdentity value. Explicit
	// relative local paths such as ../origin.git resolve against ProjectRoot.
	ProjectRepoIdentity string
	// Platform is the project's platform kind ("github", "gitlab", ...);
	// it selects the remote ref that carries the merge request head when
	// the head must be fetched by number rather than by branch, and tells
	// whether letter case counts in repository names.
	Platform string
}

// mergeRequestRemoteTarget describes how to materialize a merge request
// head locally: the fetch that makes the checkout ref available, the ref
// the new branch starts at, and the tracking remote/merge-ref pair. A fork
// head names its clone URL instead of a remote; the remote is added only when
// tracking is set up.
type mergeRequestRemoteTarget struct {
	checkoutFetch        []string
	checkoutRef          string
	temporaryCheckoutRef string
	forkCloneURL         string
	trackingRemote       string
	trackingMergeRef     string
}

// CreateWorktreeFromMergeRequest materializes an untrusted merge request head
// as a new worktree. It verifies the expected head when supplied, creates the
// worktree without checkout-time hooks or unapproved attribute programs,
// persists that isolation for later Git commands, and disables implicit
// submodule recursion. The existing repository, its configuration, provider
// metadata, remotes, and explicitly configured setup hook remain trusted.
//
// Untrusted-tree isolation requires Git 2.42.0 or newer on non-Windows
// platforms and Git for Windows 2.53.0.windows.3 or newer.
//
// The function also configures upstream tracking when possible, non-fatally
// skipping it when the fork cannot be fetched. Failures after the worktree
// exists roll it back.
func CreateWorktreeFromMergeRequest(
	ctx context.Context, opts MergeRequestWorktreeOptions,
) (CreateWorktreeResult, error) {
	ctx = withoutLifecycleGitRepositoryBindings(
		withLifecycleExecution(ctx, opts.Runner, opts.RunGit, opts.RunHook),
	)
	root, err := absRequired(opts.ProjectRoot, "project root")
	if err != nil {
		return CreateWorktreeResult{}, err
	}
	branch := strings.TrimSpace(opts.Branch)
	mode := opts.Mode
	if mode == CheckoutAuto {
		mode = CheckoutNewBranch
	}
	if mode > CheckoutDetached || opts.FailureCleanup > CleanupDeferred {
		return CreateWorktreeResult{}, ErrInvalidWorktreeOptions
	}
	if err := validateUpstreamPolicy(opts.Upstream); err != nil {
		return CreateWorktreeResult{}, err
	}
	if mode == CheckoutDetached && (branch != "" || opts.Path == "" || opts.Upstream.Action == UpstreamTrack) {
		return CreateWorktreeResult{}, ErrInvalidWorktreeOptions
	}
	if opts.Number < 1 {
		return CreateWorktreeResult{}, errors.New("merge request number is required")
	}
	if err := validateWorktreeConfigCompatibility(ctx, root); err != nil {
		return CreateWorktreeResult{}, err
	}
	if mode != CheckoutDetached {
		if err := validateBranchName(ctx, root, branch); err != nil {
			return CreateWorktreeResult{}, err
		}
	}
	if err := validateUntrustedTreeCheckoutGitVersion(ctx, root); err != nil {
		return CreateWorktreeResult{}, err
	}
	path, err := resolveWorktreeDestination(
		root, branch, opts.Path, opts.BaseDir,
	)
	if err != nil {
		return CreateWorktreeResult{}, err
	}
	if mode != CheckoutDetached {
		branchExisted, err := localBranchExists(ctx, root, branch)
		if err != nil {
			return CreateWorktreeResult{}, err
		}
		if mode == CheckoutNewBranch && branchExisted {
			return CreateWorktreeResult{}, fmt.Errorf("%w: %s", ErrBranchAlreadyExists, branch)
		}
		if mode == CheckoutExistingBranch && !branchExisted {
			return CreateWorktreeResult{}, fmt.Errorf("%w: %s", ErrBranchNotFound, branch)
		}
	}
	hookScript, err := resolveMergeRequestHookScript(
		root, path, opts.SetupScript,
	)
	if err != nil {
		return CreateWorktreeResult{}, err
	}
	opts.HeadRepoCloneURL, err = canonicalizeMergeRequestCloneURL(
		root, opts.HeadRepoCloneURL,
	)
	if err != nil {
		return CreateWorktreeResult{}, err
	}
	opts.ProjectRepoIdentity, err = canonicalizeMergeRequestProjectIdentity(
		root, opts.ProjectRepoIdentity,
	)
	if err != nil {
		return CreateWorktreeResult{}, err
	}

	isolation, err := prepareUntrustedTreeIsolation(ctx, root, opts.TrustedMergeDrivers)
	if err != nil {
		return CreateWorktreeResult{}, err
	}
	// Fetches and temporary-ref cleanup also write refs in the source repository.
	ctx = withLifecycleExecution(ctx, isolation.runner, opts.RunGit, opts.RunHook)
	target, err := prepareMergeRequestRemote(opts)
	if err != nil {
		return CreateWorktreeResult{}, err
	}

	out, err := runLifecycleGit(ctx, root, target.checkoutFetch...)
	if err != nil && target.temporaryCheckoutRef == "" && missingRemoteRef(out) {
		// The head branch was deleted, as after a merge. The platform still
		// serves the head by number, without a branch to track.
		opts.HeadRepoCloneURL = ""
		if target, err = prepareMergeRequestRemote(opts); err != nil {
			return CreateWorktreeResult{}, err
		}
		out, err = runLifecycleGit(ctx, root, target.checkoutFetch...)
	}
	if err != nil {
		cleanupErr := clearTemporaryMergeRequestRef(
			context.WithoutCancel(ctx), root, target.temporaryCheckoutRef,
		)
		if ctx.Err() != nil {
			return CreateWorktreeResult{}, errors.Join(ctx.Err(), cleanupErr)
		}
		return CreateWorktreeResult{}, errors.Join(
			classifyChangeRequestFetchError(out, err), cleanupErr,
		)
	}
	checkoutOID, err := resolveMergeRequestOID(ctx, root, target.checkoutRef)
	cleanupErr := clearTemporaryMergeRequestRef(
		context.WithoutCancel(ctx), root, target.temporaryCheckoutRef,
	)
	if err != nil {
		if ctx.Err() != nil {
			return CreateWorktreeResult{}, errors.Join(ctx.Err(), cleanupErr)
		}
		return CreateWorktreeResult{}, &ChangeRequestError{
			Kind:    ChangeRequestInaccessibleHead,
			Message: "resolve fetched merge request head",
			Cause:   errors.Join(err, cleanupErr),
		}
	}
	if cleanupErr != nil {
		return CreateWorktreeResult{}, cleanupErr
	}
	if expected := strings.TrimSpace(opts.ExpectedHeadSHA); expected != "" {
		expectedOID, resolveErr := resolveMergeRequestOID(ctx, root, expected)
		if resolveErr != nil || !strings.EqualFold(checkoutOID, expectedOID) {
			if ctx.Err() != nil {
				return CreateWorktreeResult{}, ctx.Err()
			}
			return CreateWorktreeResult{}, &ChangeRequestError{
				Kind: ChangeRequestHeadChanged,
				Message: fmt.Sprintf(
					"merge request head changed: expected %s, fetched %s",
					expected, checkoutOID,
				),
				Cause: resolveErr,
			}
		}
	}
	trackingEnabled := opts.Upstream.Action == UpstreamDefault && mode != CheckoutDetached &&
		target.trackingMergeRef != ""
	if trackingEnabled && target.forkCloneURL != "" {
		remote, added, err := ensureFetchRemote(
			ctx, root, forkRemoteName(target.forkCloneURL), target.forkCloneURL, opts.Platform,
		)
		if err != nil {
			return CreateWorktreeResult{}, err
		}
		target.trackingRemote = remote
		trackingRef := "refs/remotes/" + remote + "/" + strings.TrimPrefix(target.trackingMergeRef, "refs/heads/")
		// The tracking fetch is best-effort: a fork that has vanished
		// or is unreachable must not block importing via the pull ref.
		if out, err := runLifecycleGit(
			ctx, root, "fetch", "--no-tags", "--no-write-fetch-head",
			"--no-recurse-submodules", remote,
			fmt.Sprintf("+%s:%s", target.trackingMergeRef, trackingRef),
		); err != nil {
			var removeErr error
			if added {
				// A remote that cannot be fetched breaks git fetch --all.
				// git remote remove would also delete same-named tracking
				// refs that another worktree's configuration uses.
				_, removeErr = runLifecycleGit(
					context.WithoutCancel(ctx), root, "config", "--local", "--remove-section", "remote."+remote,
				)
			}
			if ctx.Err() != nil {
				return CreateWorktreeResult{}, errors.Join(ctx.Err(), removeErr)
			}
			if !optionalTrackingFetchUnavailable(out) || removeErr != nil {
				return CreateWorktreeResult{}, errors.Join(err, removeErr)
			}
			trackingEnabled = false
		} else if trackingOID, resolveErr := resolveMergeRequestOID(
			ctx, root, trackingRef,
		); resolveErr != nil || !strings.EqualFold(trackingOID, checkoutOID) {
			if ctx.Err() != nil {
				return CreateWorktreeResult{}, ctx.Err()
			}
			if resolveErr != nil {
				return CreateWorktreeResult{}, resolveErr
			}
			trackingEnabled = false
		}
	}

	upstream := opts.Upstream
	if upstream.Action == UpstreamDefault {
		upstream.Action = UpstreamLeave
		if trackingEnabled {
			upstream = UpstreamPolicy{Action: UpstreamTrack, Remote: target.trackingRemote, Ref: target.trackingMergeRef, ConfigurePush: true}
		}
	}
	baseRef := checkoutOID
	if mode == CheckoutExistingBranch {
		oid, err := resolveMergeRequestOID(ctx, root, "refs/heads/"+branch)
		if err != nil {
			return CreateWorktreeResult{}, err
		}
		if oid != checkoutOID {
			return CreateWorktreeResult{}, &ChangeRequestError{Kind: ChangeRequestHeadChanged, Message: "existing branch differs from fetched request head"}
		}
		baseRef = ""
	}
	return createWorktreeOnDisk(ctx, CreateWorktreeOptions{
		ProjectRoot: root, Branch: branch, Path: path, BaseRef: baseRef,
		Mode: mode, Checkout: CheckoutIsolated, NoCheckout: opts.NoCheckout,
		Upstream: upstream, FailureCleanup: opts.FailureCleanup, SetupScript: hookScript,
		WorktreeName: opts.WorktreeName, HookEnvironmentPrefix: opts.HookEnvironmentPrefix,
		Runner: opts.Runner, RunGit: opts.RunGit, RunHook: opts.RunHook,
	}, &isolation, true)
}

// prepareMergeRequestRemote decides how to fetch the merge request head.
// Same-repo heads fetch the branch from the project remote with tracking;
// fork heads fetch the checkout from the platform pull ref while tracking
// a dedicated fork remote; heads with no clone URL fetch the pull ref with
// no tracking.
func prepareMergeRequestRemote(
	opts MergeRequestWorktreeOptions,
) (mergeRequestRemoteTarget, error) {
	headBranch := strings.TrimSpace(opts.HeadBranch)
	projectRemote := strings.TrimSpace(opts.ProjectRemote)
	if projectRemote == "" {
		projectRemote = "origin"
	}

	cloneURL := strings.TrimSpace(opts.HeadRepoCloneURL)
	sameRepo := headBranch != "" && cloneURL != "" &&
		opts.ProjectRepoIdentity != "" &&
		mergeRequestRepositoriesEqual(opts.Platform, cloneURL, opts.ProjectRepoIdentity)
	if sameRepo {
		return mergeRequestRemoteTarget{
			checkoutFetch: []string{
				"fetch", "--no-tags", "--no-write-fetch-head",
				"--no-recurse-submodules", projectRemote,
				fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s",
					headBranch, projectRemote, headBranch),
			},
			checkoutRef:      "refs/remotes/" + projectRemote + "/" + headBranch,
			trackingRemote:   projectRemote,
			trackingMergeRef: "refs/heads/" + headBranch,
		}, nil
	}

	// The platform's merge-request head ref (refs/pull/<n>/head on GitHub,
	// Forgejo, and Gitea; refs/merge-requests/<n>/head on GitLab) carries
	// the head commit regardless of where the head branch lives.
	headRef := mergeRequestHeadRef(opts.Platform, opts.Number)
	localRef, err := temporaryMergeRequestRef(opts.Number)
	if err != nil {
		return mergeRequestRemoteTarget{}, err
	}
	pullRefFetch := []string{
		"fetch", "--no-tags", "--no-write-fetch-head",
		"--no-recurse-submodules", projectRemote,
		fmt.Sprintf("+%s:%s", headRef, localRef),
	}
	pullRef := localRef

	if cloneURL == "" || headBranch == "" {
		return mergeRequestRemoteTarget{
			checkoutFetch:        pullRefFetch,
			checkoutRef:          pullRef,
			temporaryCheckoutRef: pullRef,
		}, nil
	}

	return mergeRequestRemoteTarget{
		checkoutFetch:        pullRefFetch,
		checkoutRef:          pullRef,
		temporaryCheckoutRef: pullRef,
		forkCloneURL:         cloneURL,
		trackingMergeRef:     "refs/heads/" + headBranch,
	}, nil
}

func forkRemoteName(cloneURL string) string {
	if name := sanitizeRemoteName(ownerFromCloneURL(cloneURL)); name != "" {
		return name
	}
	return "mr-head"
}

func temporaryMergeRequestRef(number int) (string, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("create temporary merge request ref: %w", err)
	}
	return fmt.Sprintf(
		"refs/kit/merge-requests/%d/%x", number, suffix,
	), nil
}

func clearTemporaryMergeRequestRef(
	ctx context.Context, root, ref string,
) error {
	if ref == "" {
		return nil
	}
	out, err := runLifecycleGit(
		ctx, root, "update-ref", "--no-deref", "-d", ref,
	)
	if err != nil {
		return fmt.Errorf(
			"remove temporary merge request ref: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	return nil
}

func mergeRequestRepositoriesEqual(platform, left, right string) bool {
	leftPath, leftLocal := localClonePath(left)
	rightPath, rightLocal := localClonePath(right)
	if leftLocal || rightLocal {
		if !leftLocal || !rightLocal {
			return false
		}
		leftInfo, leftErr := os.Stat(leftPath)
		rightInfo, rightErr := os.Stat(rightPath)
		if leftErr == nil && rightErr == nil {
			return os.SameFile(leftInfo, rightInfo)
		}
		return filepath.Clean(leftPath) == filepath.Clean(rightPath)
	}
	same := func(a, b string) bool { return a == b }
	if platformIgnoresRepositoryCase(platform) && gitremote.RemoteHost(left) != "" {
		same = strings.EqualFold // callers can pass an identity in lower case
	}
	leftIdentity := CloneURLIdentity(left)
	return same(leftIdentity, strings.TrimSpace(right)) || same(leftIdentity, CloneURLIdentity(right))
}

// platformIgnoresRepositoryCase reports whether names that differ only in case
// always mean the same repository. Elsewhere they can be two repositories, and
// taking them for one could push to the wrong one.
func platformIgnoresRepositoryCase(platform string) bool {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "github", "gitlab", "gitea", "forgejo", "bitbucket":
		return true
	}
	return false
}

func localClonePath(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", false
	}
	if parsed, err := url.Parse(value); err == nil &&
		strings.EqualFold(parsed.Scheme, "file") && gitremote.IsLocal(value) &&
		(parsed.Host == "" || strings.EqualFold(parsed.Host, "localhost")) {
		path := parsed.Path
		if runtime.GOOS == "windows" && len(path) >= 3 &&
			path[0] == '/' && path[2] == ':' {
			path = path[1:]
		}
		return filepath.FromSlash(path), true
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value), true
	}
	return "", false
}

func mergeRequestHeadRef(platform string, number int) string {
	if strings.EqualFold(strings.TrimSpace(platform), "gitlab") {
		return fmt.Sprintf("refs/merge-requests/%d/head", number)
	}
	return fmt.Sprintf("refs/pull/%d/head", number)
}

func canonicalizeMergeRequestCloneURL(root, raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "", errors.New("invalid merge request clone URL")
		}
		scheme := strings.ToLower(parsed.Scheme)
		sshUsernameOnly := scheme == "ssh" ||
			scheme == "git+ssh" || scheme == "ssh+git"
		_, hasPassword := parsed.User.Password()
		if hasPassword || parsed.RawQuery != "" || parsed.Fragment != "" ||
			(parsed.User != nil && !sshUsernameOnly) {
			return "", errors.New(
				"merge request clone URL must not contain embedded credentials, query parameters, or fragments",
			)
		}
	}
	if value == "" || strings.Contains(value, "://") ||
		looksLikeSCPRemote(value) || filepath.IsAbs(value) {
		return value, nil
	}
	absolute, err := filepath.Abs(filepath.Join(root, value))
	if err != nil {
		return "", fmt.Errorf("resolve merge request clone URL: %w", err)
	}
	return filepath.Clean(absolute), nil
}

func canonicalizeMergeRequestProjectIdentity(
	root, raw string,
) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "." || value == ".." ||
		strings.HasPrefix(value, "./") ||
		strings.HasPrefix(value, "../") ||
		strings.HasPrefix(value, `.\`) ||
		strings.HasPrefix(value, `..\`) {
		return canonicalizeMergeRequestCloneURL(root, value)
	}
	return value, nil
}

func looksLikeSCPRemote(value string) bool {
	prefix, _, found := strings.Cut(value, ":")
	return found && prefix != "" &&
		!strings.ContainsAny(prefix, `/\`) &&
		(len(prefix) != 1 ||
			(prefix[0] < 'a' || prefix[0] > 'z') &&
				(prefix[0] < 'A' || prefix[0] > 'Z'))
}

func resolveMergeRequestOID(ctx context.Context, root, ref string) (string, error) {
	out, err := runLifecycleGit(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf(
			"resolve %s: %w: %s", ref, err, strings.TrimSpace(string(out)),
		)
	}
	return strings.TrimSpace(string(out)), nil
}

func classifyChangeRequestFetchError(out []byte, err error) error {
	detail := strings.TrimSpace(string(out))
	kind, _ := classifyChangeRequestRemoteFailure(out)
	message := "fetch merge request head"
	if detail != "" {
		message += ": " + detail
	}
	return &ChangeRequestError{Kind: kind, Message: message, Cause: err}
}

func optionalTrackingFetchUnavailable(out []byte) bool {
	_, recognized := classifyChangeRequestRemoteFailure(out)
	return recognized
}

func missingRemoteRef(out []byte) bool {
	return strings.Contains(strings.ToLower(string(out)), "couldn't find remote ref")
}

func classifyChangeRequestRemoteFailure(
	out []byte,
) (ChangeRequestErrorKind, bool) {
	lower := strings.ToLower(string(out))
	switch {
	case strings.Contains(lower, "authentication failed"),
		strings.Contains(lower, "permission denied"),
		strings.Contains(lower, "could not read username"),
		strings.Contains(lower, "repository not found"),
		// Git's own text for a 404 puts the URL in the middle.
		strings.Contains(lower, "fatal: repository '") && strings.Contains(lower, "' not found"),
		strings.Contains(lower, "requested url returned error: 401"),
		strings.Contains(lower, "requested url returned error: 403"):
		return ChangeRequestAuthentication, true
	case strings.Contains(lower, "could not resolve host"),
		strings.Contains(lower, "failed to connect"),
		strings.Contains(lower, "connection timed out"),
		strings.Contains(lower, "operation timed out"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "no route to host"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "recv failure"),
		strings.Contains(lower, "ssl certificate problem"),
		strings.Contains(lower, "server certificate verification failed"),
		strings.Contains(lower, "gnutls_handshake() failed"),
		strings.Contains(lower, "tls connection"),
		strings.Contains(lower, "ssl_connect"),
		strings.Contains(lower, "schannel:"):
		return ChangeRequestNetwork, true
	case strings.Contains(lower, "requested url returned error:"),
		strings.Contains(lower, "does not appear to be a git repository"),
		strings.Contains(lower, "could not read from remote repository"),
		missingRemoteRef(out):
		return ChangeRequestInaccessibleHead, true
	default:
		return ChangeRequestInaccessibleHead, false
	}
}

// ensureFetchRemote returns the name of a remote pointing at cloneURL and
// whether it had to add one. Name collisions with other URLs fall back to
// numbered suffixes.
func ensureFetchRemote(
	ctx context.Context, root, preferredName, cloneURL, platform string,
) (name string, added bool, err error) {
	const maxAttempts = 100
	out, err := runLifecycleGit(ctx, root, "remote")
	if err != nil {
		return "", false, fmt.Errorf(
			"list configured remotes: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	remoteNames := make(map[string]string)
	for name := range strings.SplitSeq(string(out), "\n") {
		if name = strings.TrimSpace(name); name != "" {
			remoteNames[strings.ToLower(name)] = name
		}
	}
	candidate := preferredName
	for attempt := 2; attempt < maxAttempts+2; attempt++ {
		existingName, exists := remoteNames[strings.ToLower(candidate)]
		if !exists {
			// The remote does not exist yet; claim the name.
			if out, addErr := runLifecycleGit(
				ctx, root, "remote", "add", candidate, cloneURL,
			); addErr != nil {
				return "", false, fmt.Errorf(
					"add remote %s: %w: %s", candidate, addErr,
					strings.TrimSpace(string(out)),
				)
			}
			return candidate, true, nil
		}
		existing, err := runLifecycleGit(
			ctx, root, "config", "--get",
			"remote."+existingName+".url",
		)
		if err != nil {
			if gitcmd.IsExitCode(err, 1) {
				candidate = fmt.Sprintf("%s-%d", preferredName, attempt)
				continue
			}
			return "", false, fmt.Errorf(
				"inspect remote %s URL: %w: %s", existingName, err,
				strings.TrimSpace(string(existing)),
			)
		}
		existingURL := strings.TrimSpace(string(existing))
		if existingURL == cloneURL ||
			CloneURLIdentity(existingURL) == CloneURLIdentity(cloneURL) ||
			gitremote.RemoteHost(existingURL) != "" && mergeRequestRepositoriesEqual(platform, cloneURL, existingURL) {
			return existingName, false, nil
		}
		candidate = fmt.Sprintf("%s-%d", preferredName, attempt)
	}
	return "", false, fmt.Errorf(
		"no unique remote name for %s after %d attempts",
		cloneURL, maxAttempts,
	)
}

var remoteNameSanitizer = regexp.MustCompile(`[^A-Za-z0-9]+`)

// sanitizeRemoteName folds a repository owner into a git-safe remote name.
func sanitizeRemoteName(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	return strings.Trim(
		remoteNameSanitizer.ReplaceAllString(trimmed, "-"), "-",
	)
}

// CloneURLIdentity normalizes a clone URL to a comparable identity:
// "host/owner/name" for URL and scp-like forms (lowercased host, ".git"
// stripped), or the trimmed input for anything else (such as local paths).
func CloneURLIdentity(rawURL string) string {
	return gitremote.CloneURLIdentity(rawURL)
}

// ownerFromCloneURL extracts the repository owner segment from a clone
// URL identity ("host/owner/name"). Identities without that shape (local
// paths) yield "".
func ownerFromCloneURL(rawURL string) string {
	identity := CloneURLIdentity(rawURL)
	if _, after, ok := strings.Cut(identity, "/"); ok {
		if owner, _, ok := strings.Cut(after, "/"); ok && owner != "" {
			return owner
		}
	}
	return ""
}
