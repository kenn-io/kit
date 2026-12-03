package yamlnode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v3"
)

func TestResolveAlias(t *testing.T) {
	target := &yaml.Node{Kind: yaml.ScalarNode, Value: "ok"}
	alias1 := &yaml.Node{Kind: yaml.AliasNode, Alias: target}
	alias2 := &yaml.Node{Kind: yaml.AliasNode, Alias: alias1}

	assert.Nil(t, ResolveAlias(nil))
	assert.Same(t, target, ResolveAlias(target))
	assert.Same(t, target, ResolveAlias(alias2))

	cycleA := &yaml.Node{Kind: yaml.AliasNode}
	cycleB := &yaml.Node{Kind: yaml.AliasNode, Alias: cycleA}
	cycleA.Alias = cycleB
	assert.Nil(t, ResolveAlias(cycleA))
}
