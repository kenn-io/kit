// Package mcpskills serves caller-bundled Markdown guides through the MCP
// Skills extension. It never reads files or executes guide content.
package mcpskills

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kit/okf"
)

// Entry describes a guide without its Markdown body.
type Entry struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

// Guide contains authored Markdown supplied at server construction time.
type Guide struct {
	Entry
	Markdown string
}

// Config selects the application identifier and ordered bundled guides.
type Config struct {
	App    string
	Guides []Guide
}
type storedGuide struct {
	entry        Entry
	uri, content string
}

// Catalog is an immutable snapshot, safe to use concurrently on multiple servers.
// Construct one with New; the zero value is not usable.
type Catalog struct{ guides []storedGuide }

var slug = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// New validates and snapshots the guides. Markdown is the body without frontmatter.
func New(config Config) (*Catalog, error) {
	if !slug.MatchString(config.App) {
		return nil, fmt.Errorf("app must match %s", slug)
	}
	if len(config.Guides) == 0 {
		return nil, errors.New("skills catalog requires at least one guide")
	}
	c := &Catalog{guides: make([]storedGuide, 0, len(config.Guides))}
	seen := make(map[string]bool, len(config.Guides))
	for i, g := range config.Guides {
		if !slug.MatchString(g.Name) {
			return nil, fmt.Errorf("guide %d name must match %s", i, slug)
		}
		if seen[g.Name] {
			return nil, fmt.Errorf("duplicate guide name %q", g.Name)
		}
		seen[g.Name] = true
		for _, f := range []struct{ name, value string }{{"title", g.Title}, {"summary", g.Summary}, {"Markdown", g.Markdown}} {
			if !utf8.ValidString(f.value) || strings.TrimSpace(f.value) == "" {
				return nil, fmt.Errorf("guide %q %s must be nonblank valid UTF-8", g.Name, f.name)
			}
		}
		for _, f := range []struct{ name, value string }{{"title", g.Title}, {"summary", g.Summary}} {
			if strings.IndexFunc(f.value, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) >= 0 {
				return nil, fmt.Errorf("guide %q %s must be a single line without control characters", g.Name, f.name)
			}
		}
		if _, err := okf.Parse([]byte(g.Markdown)); err == nil {
			return nil, fmt.Errorf("guide %q Markdown must not include its own frontmatter", g.Name)
		}
		doc := okf.New([]byte(g.Markdown))
		if err := doc.Metadata.Encode(map[string]string{"name": g.Name, "description": g.Summary}); err != nil {
			return nil, fmt.Errorf("guide %q frontmatter: %w", g.Name, err)
		}
		content, err := doc.Marshal()
		if err != nil {
			return nil, fmt.Errorf("guide %q frontmatter: %w", g.Name, err)
		}
		c.guides = append(c.guides, storedGuide{entry: g.Entry, uri: "skill://" + config.App + "/" + g.Name + "/SKILL.md", content: string(content)})
	}
	return c, nil
}

func (g storedGuide) skill() *skills.Skill {
	return &skills.Skill{
		URI:         g.uri,
		Frontmatter: skills.Frontmatter{"name": g.entry.Name, "description": g.entry.Summary},
		Resources: skills.StaticResources(&skills.Resource{
			URI: g.uri, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(g.content))), Size: int64(len(g.content)),
		}),
	}
}

// Entries returns an independent copy of the metadata in authored order.
func (c *Catalog) Entries() []Entry {
	out := make([]Entry, len(c.guides))
	for i, g := range c.guides {
		out[i] = g.entry
	}
	return out
}

// NewServer constructs a server advertising and serving this catalog. Options
// and capabilities are copied; applications add their own tools afterward.
func (c *Catalog) NewServer(impl *mcp.Implementation, options *mcp.ServerOptions) (*mcp.Server, error) {
	var opts mcp.ServerOptions
	if options != nil {
		opts = *options
	}
	// Preserve the SDK default for callers who do not supply capabilities.
	//nolint:staticcheck // The SDK still enables logging by default.
	caps := mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
	if opts.Capabilities != nil {
		caps = *opts.Capabilities
		caps.Extensions = maps.Clone(caps.Extensions)
	}
	caps.AddExtension(skills.ExtensionID, nil)
	opts.Capabilities = &caps
	server := mcp.NewServer(impl, &opts)
	entries := make([]*skills.Skill, 0, len(c.guides))
	for _, g := range c.guides {
		entries = append(entries, g.skill())
		server.AddResource(&mcp.Resource{URI: g.uri, Name: g.entry.Name, Title: g.entry.Title, Description: g.entry.Summary, MIMEType: "text/markdown", Size: int64(len(g.content))}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: g.uri, MIMEType: "text/markdown", Text: g.content}}}, nil
		})
	}
	if err := skills.Add(server, entries, nil); err != nil {
		return nil, fmt.Errorf("register skills: %w", err)
	}
	return server, nil
}
