package agentmcp

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Transport selects an MCP connection protocol.
type Transport string

const (
	TransportStdio Transport = "stdio"
	TransportHTTP  Transport = "http"
	TransportSSE   Transport = "sse"
)

// Server describes a stdio command or remote endpoint. With no Transport,
// URL selects streamable HTTP and Command selects stdio. Use TransportSSE
// explicitly for SSE endpoints; this package never guesses from a URL suffix.
// Command, Args, Env, and EnvVars belong to stdio; URL and Headers belong to HTTP.
// Gemini CLI and Qwen Code expand $NAME in Args, Env, and Headers, so their
// profiles refuse that form. ${NAME} is a reference: most clients replace it
// with the environment variable, so it cannot be passed as literal text.
type Server struct {
	Transport Transport
	Command   string
	Args      []string
	Env       map[string]string
	URL       string
	Headers   map[string]string
	// EnvVars names variables Codex passes to the command when set.
	// List names even when unset. Other agents ignore them.
	EnvVars []string
	// BearerTokenEnvVar references a client environment variable for Claude or
	// Codex remote servers. It cannot accompany an Authorization header.
	// Names must match [A-Za-z_][A-Za-z0-9_]*.
	BearerTokenEnvVar string
	// PreviousBearerTokenEnvVar identifies the previously supplied variable to
	// remove when BearerTokenEnvVar is empty. Other credentials are preserved.
	// An unrecorded entry still using it is adopted as the application's.
	PreviousBearerTokenEnvVar string
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateURL(value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("MCP URL must be an absolute HTTP or HTTPS endpoint")
	}
	return nil
}

// bareExpansion matches the $NAME form that Gemini CLI and Qwen Code replace
// with an environment variable. Gemini CLI removes an unknown name.
var bareExpansion = regexp.MustCompile(`\$\w`)

func (server Server) native(agent Agent) (map[string]any, error) {
	entry := map[string]any{}
	transport := server.Transport
	if transport == "" {
		transport = TransportStdio
		if server.URL != "" {
			transport = TransportHTTP
		}
	}
	if transport != TransportStdio && transport != TransportHTTP && transport != TransportSSE {
		return nil, fmt.Errorf("unsupported MCP transport %q", transport)
	}
	if transport == TransportSSE && agent == AgentCodex {
		return nil, errors.New("the Codex profile requires streamable HTTP or stdio")
	}
	if agent == AgentGemini || agent == AgentQwen {
		values := slices.AppendSeq(slices.Clone(server.Args), maps.Values(server.Env))
		if slices.ContainsFunc(slices.AppendSeq(values, maps.Values(server.Headers)), bareExpansion.MatchString) {
			return nil, errors.New("an MCP argument, environment value, or header contains $ before a name, which the client would replace; pass an environment reference as ${NAME}")
		}
	}
	for _, name := range []string{server.BearerTokenEnvVar, server.PreviousBearerTokenEnvVar} {
		if name != "" && !envName.MatchString(name) {
			return nil, errors.New("MCP bearer token environment variable must be a valid identifier")
		}
	}
	if server.BearerTokenEnvVar != "" {
		if transport == TransportStdio {
			return nil, errors.New("MCP stdio server cannot include a bearer token environment variable")
		}
		if agent != AgentClaude && agent != AgentCodex {
			return nil, fmt.Errorf("bearer token environment references are unsupported for MCP agent %q", agent)
		}
		for header := range server.Headers {
			if strings.EqualFold(header, "Authorization") {
				return nil, errors.New("MCP bearer token environment variable conflicts with Authorization header")
			}
		}
	}
	if server.URL != "" {
		if transport == TransportStdio {
			return nil, errors.New("MCP stdio server cannot include a URL")
		}
		if server.Command != "" || len(server.Args) != 0 || len(server.Env) != 0 || len(server.EnvVars) != 0 {
			return nil, errors.New("MCP HTTP server cannot include stdio fields")
		}
		if err := validateURL(server.URL); err != nil {
			return nil, err
		}
		urlKey, headerKey := "url", "headers"
		if (agent == AgentGemini || agent == AgentQwen) && transport == TransportHTTP {
			urlKey = "httpUrl"
		}
		if agent == AgentCodex {
			headerKey = "http_headers"
		}
		entry[urlKey] = server.URL
		if len(server.Headers) != 0 {
			entry[headerKey] = server.Headers
		}
		if server.BearerTokenEnvVar != "" {
			if agent == AgentCodex {
				entry["bearer_token_env_var"] = server.BearerTokenEnvVar
			} else {
				headers := maps.Clone(server.Headers)
				if headers == nil {
					headers = map[string]string{}
				}
				headers["Authorization"] = "Bearer ${" + server.BearerTokenEnvVar + "}"
				entry[headerKey] = headers
			}
		}
		if agent == AgentClaude || agent == AgentDroid || agent == AgentCopilot {
			entry["type"] = string(transport)
		}
		if agent == AgentGemini && transport == TransportSSE {
			// Gemini CLI reads a URL without a type as streamable HTTP.
			entry["type"] = "sse"
		}
		if agent == AgentHermes && transport == TransportSSE {
			entry["transport"] = "sse"
		}
	} else {
		if transport != TransportStdio {
			return nil, errors.New("MCP remote server requires a URL")
		}
		if strings.TrimSpace(server.Command) == "" {
			return nil, errors.New("MCP server requires a command or URL")
		}
		if len(server.Headers) != 0 {
			return nil, errors.New("MCP stdio server cannot include HTTP headers")
		}
		entry["command"] = server.Command
		if len(server.Args) != 0 {
			entry["args"] = server.Args
		}
		if len(server.Env) != 0 {
			entry["env"] = server.Env
		}
		var names []string
		for _, name := range server.EnvVars {
			if !envName.MatchString(name) {
				return nil, errors.New("MCP environment variable must be a valid identifier")
			}
			if agent == AgentCodex && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if len(names) != 0 {
			entry["env_vars"] = names
		}
		if agent == AgentClaude || agent == AgentDroid {
			entry["type"] = "stdio"
		}
		if agent == AgentCopilot {
			entry["type"] = "local"
		}
	}
	if agent == AgentCopilot {
		entry["tools"] = []string{"*"}
	}
	return entry, nil
}

// entryHasLiteralCredential reports whether a merged server config entry embeds
// a literal credential (such as an Authorization header, a token in its
// environment, or URL userinfo) rather than a pure environment variable
// reference.
func entryHasLiteralCredential(entry map[string]any) bool {
	for _, key := range []string{"url", "httpUrl"} {
		if raw, ok := entry[key].(string); ok && urlHasCredential(raw) {
			return true
		}
	}
	for _, key := range []string{"headers", "http_headers", "env"} {
		switch values := entry[key].(type) {
		case map[string]string:
			for name, value := range values {
				if isLiteralCredential(name, value) {
					return true
				}
			}
		case map[string]any:
			for name, raw := range values {
				if value, ok := raw.(string); ok && isLiteralCredential(name, value) {
					return true
				}
			}
		}
	}
	switch args := entry["args"].(type) {
	case []string:
		return argsHaveCredential(args)
	case []any:
		values := make([]string, len(args))
		for i, raw := range args {
			values[i], _ = raw.(string)
		}
		return argsHaveCredential(values)
	}
	return false
}

// argsHaveCredential recognizes a URL with a credential and a value for a flag
// or variable whose name usually holds a secret, as --token=x, --token x, or
// TOKEN=x.
func argsHaveCredential(args []string) bool {
	for i, arg := range args {
		name, value, joined := strings.Cut(arg, "=")
		if !joined && strings.HasPrefix(arg, "-") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			value = args[i+1]
		}
		if urlHasCredential(arg) || isLiteralCredential(name, value) {
			return true
		}
	}
	return false
}

// urlHasCredential reports whether value is a URL with a user part or with a
// literal secret in its query, such as ?api_key=secret.
func urlHasCredential(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" {
		return false
	}
	if u.User != nil {
		return true
	}
	for name, values := range u.Query() {
		for _, value := range values {
			if value != "" && !isPureEnvRef(value) && credentialName.MatchString(name) {
				return true
			}
		}
	}
	return false
}

// credentialName matches header and environment variable names that usually
// hold a secret, such as X-API-Key, GITHUB_TOKEN and PGPASSWORD, but not
// MAX_TOKENS or SSH_AUTH_SOCK.
var credentialName = regexp.MustCompile(
	`(?i)(?:api[_-]?key|authorization|passw(?:or)?d|passphrase|secret|token|(?:^|[_-])(?:auth|cookie|credentials?|key|pass|pat|pwd))$`)

func isLiteralCredential(name, value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || isPureEnvRef(trimmed) {
		return false
	}
	return credentialName.MatchString(name) || urlHasCredential(trimmed) ||
		strings.HasPrefix(strings.ToLower(trimmed), "bearer ")
}

func isPureEnvRef(value string) bool {
	rest := value
	if len(rest) >= len("bearer ") && strings.EqualFold(rest[:len("bearer ")], "bearer ") {
		rest = strings.TrimSpace(rest[len("bearer "):])
	}
	if !strings.HasPrefix(rest, "${") || !strings.HasSuffix(rest, "}") {
		return false
	}
	return envName.MatchString(rest[2 : len(rest)-1])
}
