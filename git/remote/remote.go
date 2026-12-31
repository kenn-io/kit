// Package gitremote validates forge repository identities, clone paths, and
// remote URLs.
//
// The helpers are intentionally conservative around filesystem paths: host,
// owner, and repository names are treated as path components only after
// rejecting absolute paths, traversal, empty path segments, and backslashes.
// Remote URL validation accepts local paths for test fixtures, but verifies
// host and owner/name when a remote URL exposes those pieces.
package gitremote

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/internal/redact"
)

// Identity identifies a repository on a forge host.
type Identity struct {
	// Host is the forge hostname, for example "github.com".
	Host string
	// Owner is the repository owner or namespace. Slash-separated group paths
	// are allowed for forges such as GitLab.
	Owner string
	// Name is the repository name without a ".git" suffix.
	Name string
}

// ClonePath returns {baseDir}/{host}/{owner}/{name}.git after validating every
// segment against absolute paths, traversal, empty path parts, and backslashes.
func ClonePath(baseDir string, id Identity) (string, error) {
	if err := validatePathValue("host", id.Host, false, false); err != nil {
		return "", err
	}
	if err := validatePathValue("owner", id.Owner, true, false); err != nil {
		return "", err
	}
	if err := validatePathValue("name", id.Name, false, false); err != nil {
		return "", err
	}
	clonePath := filepath.Join(baseDir, id.Host, id.Owner, id.Name+".git")
	rel, err := relativeClonePath(baseDir, clonePath)
	if err != nil {
		return "", err
	}
	if err := validatePathValue("relative", rel, true, false); err != nil {
		return "", err
	}
	return clonePath, nil
}

func relativeClonePath(baseDir, clonePath string) (string, error) {
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve clone base: %w", err)
	}
	cloneAbs, err := filepath.Abs(clonePath)
	if err != nil {
		return "", fmt.Errorf("resolve clone path: %w", err)
	}
	rel, err := filepath.Rel(baseAbs, cloneAbs)
	if err != nil {
		return "", fmt.Errorf("resolve clone relative path: %w", err)
	}
	return filepath.ToSlash(rel), nil
}

func validatePathValue(label, value string, allowSlash, allowEmpty bool) error {
	if value == "" && allowEmpty {
		return nil
	}
	if value == "" || strings.TrimSpace(value) != value || filepath.IsAbs(value) || strings.Contains(value, "\\") {
		return fmt.Errorf("unsafe clone path %s %q", label, value)
	}
	if !allowSlash && strings.Contains(value, "/") {
		return fmt.Errorf("unsafe clone path %s %q", label, value)
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("unsafe clone path %s %q", label, value)
		}
	}
	return nil
}

// ValidateRemoteIdentity verifies that remoteURL belongs to id when the remote
// spelling exposes a host and repository path. Local paths and file:// remotes
// are accepted because test fixtures often use them.
func ValidateRemoteIdentity(id Identity, remoteURL string) error {
	if err := ValidateRemoteHost(id.Host, remoteURL); err != nil {
		return err
	}
	actualRepo := RemoteRepoPath(remoteURL)
	if actualRepo == "" {
		return nil
	}
	expectedRepo := strings.Trim(strings.TrimSpace(id.Owner)+"/"+strings.TrimSpace(id.Name), "/")
	if !strings.EqualFold(actualRepo, expectedRepo) {
		return fmt.Errorf("clone remote %q does not match configured repo %q", redact.URL(remoteURL), expectedRepo)
	}
	return nil
}

// ValidateRemoteHost verifies that remoteURL belongs to expectedHost when the
// remote spelling exposes a host. Local paths and file:// remotes are accepted.
func ValidateRemoteHost(expectedHost, remoteURL string) error {
	if err := validateRemoteURLSyntax(remoteURL); err != nil {
		return err
	}
	actualHost, defPort := remoteHostAndDefaultPort(remoteURL)
	if actualHost == "" {
		return nil
	}
	if actualHost != normalizeHostForDefaultPort(expectedHost, defPort) {
		// The parsed host can be part of a password, so name the masked URL.
		return fmt.Errorf("clone remote %q does not match configured platform host %q", redact.URL(remoteURL), expectedHost)
	}
	return nil
}

func validateRemoteURLSyntax(remoteURL string) error {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return nil
	}
	if strings.ContainsAny(remoteURL, "\r\n\x00") {
		return fmt.Errorf("remote URL %q contains a control character", redact.URL(remoteURL))
	}
	if IsLocal(remoteURL) {
		return nil
	}
	if scheme, rest, ok := strings.Cut(remoteURL, "://"); ok {
		if strings.ContainsRune(remoteURL, '#') {
			return fmt.Errorf("remote URL %q must not contain a fragment", redact.URL(remoteURL))
		}
		lowerScheme := strings.ToLower(scheme)
		if (lowerScheme == "ssh" || lowerScheme == "git+ssh" || lowerScheme == "ssh+git") && strings.ContainsRune(remoteURL, '?') {
			return fmt.Errorf("ssh remote URL %q must not contain a query string", redact.URL(remoteURL))
		}
		authority, _, _ := strings.Cut(rest, "/")
		if strings.ContainsAny(authority, `%?\`) {
			return fmt.Errorf("remote URL %q contains an ambiguous authority", redact.URL(remoteURL))
		}
		u, err := url.Parse(remoteURL)
		if err != nil || u.Host == "" {
			return fmt.Errorf("invalid remote URL %q", redact.URL(remoteURL))
		}
		rawHost := authority
		if at := strings.LastIndex(rawHost, "@"); at >= 0 {
			rawHost = rawHost[at+1:]
		}
		if rawHost != u.Host {
			return fmt.Errorf("remote URL %q has ambiguous host authority", redact.URL(remoteURL))
		}
		if strings.HasPrefix(u.Hostname(), "-") {
			return fmt.Errorf("remote URL %q has a host that starts with a dash", redact.URL(remoteURL))
		}
		if u.User != nil && strings.HasPrefix(u.User.Username(), "-") {
			return fmt.Errorf("remote URL %q has an invalid user", redact.URL(remoteURL))
		}
		return nil
	}
	if prefix, _, ok := strings.Cut(remoteURL, ":"); ok && !strings.Contains(prefix, "/") {
		if strings.ContainsAny(prefix, "%?#\\ \t") {
			return fmt.Errorf("remote URL %q contains an ambiguous host prefix", redact.URL(remoteURL))
		}
		host := prefix
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		if host == "" || strings.HasPrefix(host, "-") {
			return fmt.Errorf("remote URL %q has invalid host %q", redact.URL(remoteURL), host)
		}
	}
	return nil
}

// RemoteHost extracts the host from HTTPS/SSH URLs and SCP-like remotes.
func RemoteHost(remoteURL string) string {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" || IsLocal(remoteURL) {
		return ""
	}
	if u, err := url.Parse(remoteURL); err == nil && u.Host != "" {
		return u.Host
	}
	prefix, _, ok := strings.Cut(remoteURL, ":")
	if !ok || strings.Contains(prefix, "/") {
		return ""
	}
	if at := strings.LastIndex(prefix, "@"); at >= 0 {
		prefix = prefix[at+1:]
	}
	return prefix
}

// RemoteRepoPath extracts owner/name from HTTPS/SSH URLs and SCP-like remotes.
func RemoteRepoPath(remoteURL string) string {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" || IsLocal(remoteURL) {
		return ""
	}
	var repoPath string
	if u, err := url.Parse(remoteURL); err == nil && u.Host != "" {
		repoPath = u.Path
	} else {
		prefix, path, ok := strings.Cut(remoteURL, ":")
		if !ok || strings.Contains(prefix, "/") {
			return ""
		}
		repoPath = path
	}
	repoPath = strings.Trim(strings.TrimSpace(repoPath), "/")
	repoPath = strings.TrimSuffix(repoPath, ".git")
	if repoPath == "" || strings.Contains(repoPath, "\\") {
		return ""
	}
	return repoPath
}

// CloneURLIdentity normalizes a hosted clone URL to "host/owner/name",
// preserving repository-path case. Local paths and unrecognized spellings
// are returned trimmed.
func CloneURLIdentity(remoteURL string) string {
	trimmed := strings.TrimSpace(remoteURL)
	if trimmed == "" {
		return ""
	}
	host := cloneURLHost(trimmed)
	repoPath := RemoteRepoPath(trimmed)
	if host == "" || repoPath == "" {
		return trimmed
	}
	return host + "/" + repoPath
}

func cloneURLHost(remoteURL string) string {
	host, _ := remoteHostAndDefaultPort(remoteURL)
	return host
}

func remoteHostAndDefaultPort(remoteURL string) (host, defPort string) {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" || IsLocal(remoteURL) {
		return "", ""
	}
	if parsed, err := url.Parse(remoteURL); err == nil && parsed.Host != "" {
		defPort = defaultPort(parsed.Scheme)
		return normalizeHostForDefaultPort(parsed.Host, defPort), defPort
	}
	return NormalizeHost(RemoteHost(remoteURL)), "443"
}

func normalizeHostForDefaultPort(host, defPort string) string {
	host = strings.TrimSpace(host)
	if h, p, err := net.SplitHostPort(host); err == nil {
		h = strings.ToLower(h)
		if p == "" || (defPort != "" && p == defPort) {
			return h
		}
		return net.JoinHostPort(h, p)
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

func defaultPort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	case "ssh", "git+ssh", "ssh+git":
		return "22"
	case "git":
		return "9418"
	default:
		return ""
	}
}

// IsLocal reports whether remoteURL is a local filesystem remote under Git's
// transport rules: file:// URLs, paths without a colon before the first slash,
// and (on Windows) DOS drive-letter paths without a second colon.
func IsLocal(remoteURL string) bool {
	return isLocalRemote(remoteURL, runtime.GOOS)
}

func isLocalRemote(remoteURL, goos string) bool {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return false
	}
	if strings.HasPrefix(remoteURL, "file://") {
		return true
	}
	if strings.Contains(remoteURL, "://") {
		return false
	}
	colon := strings.IndexByte(remoteURL, ':')
	if colon < 0 {
		return true
	}
	if slash := strings.IndexByte(remoteURL, '/'); slash >= 0 && slash < colon {
		return true
	}
	if goos == "windows" {
		return isWindowsDriveRemote(remoteURL)
	}
	return false
}

func isWindowsDriveRemote(value string) bool {
	if len(value) < 2 || value[1] != ':' {
		return false
	}
	drive := value[0]
	if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
		return false
	}
	return !strings.ContainsAny(value[2:], `:<>|"?*`)
}

// NormalizeHost lowercases host, trims IPv6 brackets, and removes :443.
func NormalizeHost(host string) string {
	return normalizeHostForDefaultPort(host, "443")
}
