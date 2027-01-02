package agentmcp

import (
	"bytes"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/tailscale/hujson"
	"go.kenn.io/kit/internal/ownership"
)

func planJSON(agent Agent, original []byte, name string, entry map[string]any, owned string, replace, checkOnly bool) (plan, error) {
	input := original
	var bom []byte
	if agent == AgentGemini && len(input) >= 3 && bytes.HasPrefix(input, []byte{0xef, 0xbb, 0xbf}) {
		bom, input = bytes.Clone(input[:3]), input[3:]
	}
	if !utf8.Valid(input) {
		return plan{}, errors.New("MCP config must be valid UTF-8")
	}
	if len(bytes.TrimSpace(input)) == 0 {
		input = []byte("{}")
	}
	root, err := hujson.Parse(input)
	if err != nil {
		return plan{}, err
	}
	if agent != AgentGemini && agent != AgentQwen && agent != AgentCursor && !root.IsStandard() {
		return plan{}, errors.New("MCP config must use standard JSON")
	}
	standard := root.Clone()
	standard.Standardize()
	packed := standard.Pack()
	var doc map[string]jsontext.Value
	preserveEscapes := false
	if err := json.Unmarshal(packed, &doc); err != nil {
		// Accept lone UTF-16 surrogates (e.g. \ud83d) that JavaScript tools
		// write, and skip reformatting so untouched escapes stay verbatim.
		if err := json.Unmarshal(packed, &doc, jsontext.AllowInvalidUTF8(true)); err != nil {
			return plan{}, err
		}
		preserveEscapes = true
	}
	if doc == nil {
		return plan{}, errors.New("MCP config must be an object")
	}
	servers := map[string]jsontext.Value{}
	raw, hasServers := doc["mcpServers"]
	hasServers = hasServers && raw.Kind() != 'n' // A null section is empty.
	if hasServers {
		if err := json.Unmarshal(raw, &servers, jsontext.AllowInvalidUTF8(true)); err != nil {
			return plan{}, errors.New("mcpServers must be an object")
		}
	}
	previous, present := servers[name]
	encoded, err := encodeJSON(entry)
	if err != nil {
		return plan{}, err
	}
	var fields map[string]any
	if present {
		decoder := stdjson.NewDecoder(bytes.NewReader(previous))
		decoder.UseNumber()
		if decoder.Decode(&fields) != nil {
			fields = nil
		}
		if agent == AgentClaude && !replace && fields != nil {
			dropEmptyFields(fields)
			entry = mergeEntry(agent, fields, entry, owned)
			previous, err = encodeJSON(fields)
			if err != nil {
				return plan{}, err
			}
			encoded, err = encodeJSON(entry)
			if err != nil {
				return plan{}, err
			}
		}
		if err := previous.Canonicalize(jsontext.AllowInvalidUTF8(true)); err != nil {
			return plan{}, err
		}
		canonical := jsontext.Value(bytes.Clone(encoded))
		if err := canonical.Canonicalize(jsontext.AllowInvalidUTF8(true)); err != nil {
			return plan{}, err
		}
		if bytes.Equal(previous, canonical) {
			return plan{
				data:                 original,
				present:              true,
				previous:             fields,
				written:              entry,
				manager:              ownership.ManagedBy(fields),
				hasLiteralCredential: jsonServersHaveLiteralCredential(servers, name, entry),
			}, nil
		}
	}
	if checkOnly {
		return plan{
			changed:              true,
			present:              present,
			previous:             fields,
			written:              entry,
			manager:              ownership.ManagedBy(fields),
			hasLiteralCredential: jsonServersHaveLiteralCredential(servers, name, entry),
		}, nil
	}
	if !hasServers {
		if err := root.Patch([]byte(`[{"op":"add","path":"/mcpServers","value":{}}]`)); err != nil {
			return plan{}, err
		}
	}
	pointer := "/mcpServers/" + strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
	if target := root.Find(pointer); target != nil {
		replacement, err := hujson.Parse(encoded)
		if err != nil {
			return plan{}, err
		}
		inner := *target
		inner.BeforeExtra, inner.AfterExtra = nil, nil
		comments := jsonComments(inner)
		if !comments.IsStandard() {
			replacement.Value.(*hujson.Object).AfterExtra = comments
		}
		target.Value = replacement.Value
	} else {
		patch, err := json.Marshal([]map[string]any{{"op": "add", "path": pointer, "value": entry}}, json.Deterministic(true))
		if err != nil {
			return plan{}, err
		}
		if err := root.Patch(patch); err != nil {
			return plan{}, err
		}
	}
	// HuJSON formatting adds trailing commas to commented documents, while
	// some clients accept comments but reject trailing commas, and formatting
	// rewrites lone UTF-16 surrogate escapes to U+FFFD. Keep their layout.
	if root.IsStandard() && !preserveEscapes {
		root.Format()
	}
	bom = append(bom, root.Pack()...)
	return plan{
		data:                 bom,
		changed:              true,
		present:              present,
		previous:             fields,
		written:              entry,
		manager:              ownership.ManagedBy(fields),
		hasLiteralCredential: jsonServersHaveLiteralCredential(servers, name, entry),
	}, nil
}

func jsonServersHaveLiteralCredential(servers map[string]jsontext.Value, name string, entry map[string]any) bool {
	if entryHasLiteralCredential(entry) {
		return true
	}
	for otherName, raw := range servers {
		if otherName == name {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(raw, &fields, jsontext.AllowInvalidUTF8(true)) == nil && entryHasLiteralCredential(fields) {
			return true
		}
	}
	return false
}

func encodeJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := stdjson.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return bytes.TrimSpace(buf.Bytes()), err
}

// Extra contains only whitespace and comments already identified by HuJSON.
func jsonComments(value hujson.Value) hujson.Extra {
	comments := append(hujson.Extra(nil), value.BeforeExtra...)
	switch node := value.Value.(type) {
	case *hujson.Object:
		for _, member := range node.Members {
			comments = append(comments, jsonComments(member.Name)...)
			comments = append(comments, jsonComments(member.Value)...)
		}
		comments = append(comments, node.AfterExtra...)
	case *hujson.Array:
		for _, element := range node.Elements {
			comments = append(comments, jsonComments(element)...)
		}
		comments = append(comments, node.AfterExtra...)
	}
	return append(comments, value.AfterExtra...)
}
