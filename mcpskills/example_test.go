package mcpskills_test

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kit/mcpskills"
)

func ExampleCatalog() {
	ctx := context.Background()
	for _, app := range []string{"alpha", "beta"} {
		catalog, err := mcpskills.New(mcpskills.Config{App: app, Guides: []mcpskills.Guide{{mcpskills.Entry{Name: "workflow", Title: "Workflow", Summary: "Start here"}, "# Workflow\n"}}})
		if err != nil {
			panic(err)
		}
		server, err := catalog.NewServer(&mcp.Implementation{Name: app, Version: "1"}, nil)
		if err != nil {
			panic(err)
		}
		st, ct := mcp.NewInMemoryTransports()
		ss, err := server.Connect(ctx, st, nil)
		if err != nil {
			panic(err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil)
		if err = skills.AddMethods(client); err != nil {
			panic(err)
		}
		session, err := client.Connect(ctx, ct, nil)
		if err != nil {
			panic(err)
		}
		for skill, err := range skills.List(ctx, session, nil, nil) {
			if err != nil {
				panic(err)
			}
			resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: skill.URI})
			if err != nil {
				panic(err)
			}
			if err = skills.VerifySkillMD(skill, []byte(resource.Contents[0].Text)); err != nil {
				panic(err)
			}
			fmt.Println(skill.URI, skill.Frontmatter.Description())
		}
		_ = session.Close()
		_ = ss.Close()
	}
	// Output:
	// skill://alpha/workflow/SKILL.md Start here
	// skill://beta/workflow/SKILL.md Start here
}
