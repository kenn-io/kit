package configedit_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/configedit"
)

type doc = map[string]any

var rules = configedit.Rules{
	RowKeys: map[string][]string{
		"repos": {"owner", "name"}, "agents": {"key"}, "quick_actions": {"label", "agent"},
		"synctech_sms.sources": {"name"}, "mail.accounts": {"email"}, "inline.accounts": {"name"},
		"person.enrichment.providers": {"name"}, "groups.members": {"ids"},
	},
	CaseSensitive: func(path []string) bool { return len(path) > 0 && path[len(path)-1] == "env" },
}

func section(root doc, path string) doc {
	for k := range strings.SplitSeq(path, ".") {
		if root[k] == nil {
			root[k] = doc{}
		}
		root = root[k].(doc)
	}
	return root
}

func set(path string, value any) func(doc) {
	return func(d doc) {
		parts := strings.Split(path, ".")
		for _, k := range parts[:len(parts)-1] {
			d = section(d, k)
		}
		k := parts[len(parts)-1]
		if value == nil {
			delete(d, k)
		} else {
			d[k] = value
		}
	}
}

type editCase struct {
	name, input string
	change      func(doc)
	want        string
}

func check(t *testing.T, cases []editCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			for range 2 {
				data := []byte(input)
				out, err := configedit.Edit(data, rules, func(d doc) error { tc.change(d); return nil })
				require.NoError(t, err)
				assert.Equal(t, input, string(data))
				require.Equal(t, tc.want, string(out))
				input = string(out)
			}
		})
	}
}

func TestAddSource(t *testing.T) {
	const original = `# Local archive
data_dir   = "~/archive"

# [[mail.accounts]]
# email = "paused@example.org"
# sync = true

[web]
theme = "dark" # personal

[mail]
enabled = true

# Leave this alone
future = 1_000
`
	check(t, []editCase{{"keep all fourteen lines", original, func(d doc) {
		sms := section(d, "synctech_sms")
		if sms["sources"] == nil {
			sms["sources"] = []doc{{"name": "phone", "drive": "work"}}
		}
	}, original + "[[synctech_sms.sources]]\ndrive = 'work'\nname = 'phone'\n"}})
}

func TestSettings(t *testing.T) {
	font := set("terminal.font_size", 14)
	enable := set("integrations.tasks.enabled", true)
	const disabled = "# disabled\n# [[repos]]\n# name='a'\n"
	const first = "# Local settings\n[vector]\nenabled = false"
	const zoom = "port  = 8_091 # local\n[unknown]\nkeep = 1\n"
	const prompt = "prompt='''\n# [web]\ntheme = 2\n'''\n"
	tests := []editCase{
		{"disabled entries", disabled, font, disabled + "[terminal]\nfont_size = 14\n"},
		{"split sections", "[terminal]\nfuture=1\n[Terminal]\nFont_Size=12\n", font, "[terminal]\nfuture=1\n[Terminal]\nFont_Size=14\n"},
		{"dotted", "terminal.future=1\n", font, "terminal.future=1\nterminal.font_size = 14\n"},
		{"remove last dotted", "web.theme='dark'\n", set("web.theme", nil), ""},
		{"remove table", "[shell] # personal\ncommand = ['bash'] # login\n", set("shell", nil), "# personal\n# login\n"},
		{"reset", "airplane_mode = true # travel\n", set("airplane_mode", nil), "# travel\n"},
		{"multiline array", "[shell]\ncommand = [\n# preferred\n'bash',\n]\n", set("shell.command", []string{"zsh"}), "[shell]\n# preferred\ncommand = ['zsh']\n"},
		{"multiline inline", "shell = {\n # mine\n command=['bash'],\n}\n", set("shell.command", []string{"zsh"}), "# mine\nshell = {command = ['zsh']}\n"},
		{"mixed inline", "web = { Theme = \"light\", FutureKey = 1 }\n", set("web.theme", "dark"), "web = {FutureKey = 1, Theme = 'dark'}\n"},
		{"quoted section", "", func(d doc) { section(d, "agents")["a.b"] = doc{"enabled": true} }, "[agents.\"a.b\"]\nenabled = true\n"},
		{"quoted key", "[\"web\"]\n\"theme\" = \"system\"", set("web.theme", "dark"), "[\"web\"]\n\"theme\" = 'dark'"},
		{"quoted parent", "[\"integrations\".tasks]\nenabled = false\n", enable, "[\"integrations\".tasks]\nenabled = true\n"},
		{"dotted child", "[integrations]\ntasks.enabled = false\n", enable, "[integrations]\ntasks.enabled = true\n"},
		{"missing child", "[integrations]\nother = true\n", enable, "[integrations]\nother = true\n[integrations.tasks]\nenabled = true\n"},
		{"root sibling", "integrations.tasks.endpoint='x'\n[web]\n", enable, "integrations.tasks.endpoint='x'\nintegrations.tasks.enabled = true\n[web]\n"},
		{"ignore literal", prompt + "[web]\ntheme=1\n", set("web.theme", 3), prompt + "[web]\ntheme=3\n"},
		{"replace literal", prompt, set("prompt", "ok"), "prompt='ok'\n"},
		{"replace basic", "text=\"\"\"\n[web]\n# comment\n\"\"\" # keep\n", set("text", "new"), "text='new' # keep\n"},
		{"delimiter in comment", "x=1 # '''\ny=false\n", set("y", true), "x=1 # '''\ny=true\n"},
		{"crlf", "[Terminal]\r\nFont_Size=12\r\n", font, "[Terminal]\r\nFont_Size=14\r\n"},
		{"unchanged", "\ufeff# mine\nport = 8_091\n", set("port", 8091), "\ufeff# mine\nport = 8_091\n"},
		{"friction", "[friction]\nenabled=true\nunknown=1\n", set("friction.enabled", false), "[friction]\nenabled=false\nunknown=1\n"},
		{"zoom", zoom, set("zoom_level", 1.25), "port  = 8_091 # local\nzoom_level = 1.25\n[unknown]\nkeep = 1\n"},
		{"token", "github_token='old'\n[web]\n", set("github_token", "new"), "github_token='new'\n[web]\n"},
		{"auth", "remote_access=true\nrequire_auth=true\n", func(d doc) { delete(d, "remote_access"); d["require_auth"] = false }, "require_auth=false\n"},
		{"escapes", "path = \"\\e\\x41\"\n", set("auth_token", "new"), "path = \"\\e\\x41\"\nauth_token = 'new'\n"},
		{"vector", first, set("vector.enabled", true), "# Local settings\n[vector]\nenabled = true"},
		{"table to value", "[web]\nx=1\n[web.theme] # mine\ndark=true\n", set("web.theme", "dark"), "[web]\nx=1\ntheme = 'dark'\n# mine\n"},
		{"table to rows", "a=1\n[web]\nx=1\n", set("web", []doc{{"x": 2}}), "a=1\n[[web]]\nx = 2\n"},
		{"rows to value", "a=1\n[[web]]\nx=1\n", set("web", []string{"b"}), "a=1\nweb = ['b']\n"},
		{"header", "# title\n\n" + first, set("port", 80), "# title\n\nport = 80\n" + first},
		{"array setting", "disabled_agents=['a']\n", set("disabled_agents", []string{"a", "b"}), "disabled_agents=['a', 'b']\n"},
		{"untouched duplicates", "Port=1\nport=2\n", set("x", 1), "Port=1\nport=2\nx = 1\n"},
	}
	for _, mark := range []string{"\ufeff", "\xff\xfe", "\xfe\xff"} {
		tests = append(tests, editCase{"byte order mark", mark + first, set("cursor_secret", "new"), mark + "cursor_secret = 'new'\n" + first})
	}
	check(t, tests)
}

func TestRows(t *testing.T) {
	const a = "[[agents]]\nkey='a'\ncommand=['a']\nextra=1\n"
	const b = "# B\n[[agents]]\nkey='b'\ncommand=['b']\nextra=2\n"
	const env = "[agents.env]\nMODE='old'\n"
	const other = "# B environment\n[agents.env]\nMODE='other'\n"
	const middle = "[terminal]\nfont_size=12\n"
	const action = "[[quick_actions]]\nlabel='A'\nagent='cli'\nprompt='''\n# Steps\n# done'''\n"
	const second = "# next\n[[quick_actions]]\nlabel='B'\nagent='cli'\nprompt='b'\n"
	const deep = "[quick_actions.options]\nmodel='deep'\n"
	const repo = "[[repos]]\nowner='acme'\nname='a'\nextra=1\n"
	const pause = "# token_env='WORK'\n\n# [[repos]]\n# name='z'\n"
	const account = "[[inline.accounts]]\nname='work'\nfuture=1\n"
	const mail = "[[mail.accounts]]\nemail='a@example.org'\nsync=false\n"
	const provider = "[[person.enrichment.providers]]\nname='one'\nfuture=2\n"
	const last = "[[person.enrichment.providers]]\nname='two'\n"
	reverse := func(d doc) {
		rows := d["agents"].([]doc)
		if rows[0]["key"] == "a" {
			slices.Reverse(rows)
		}
	}
	removeA := func(d doc) {
		rows := d["agents"].([]doc)
		if rows[0]["key"] == "a" {
			d["agents"] = rows[1:]
		}
	}
	add := func(d doc) {
		rows := d["repos"].([]doc)
		if len(rows) == 1 {
			d["repos"] = append(rows, doc{"owner": "acme", "name": "d"})
		}
	}
	check(t, []editCase{
		{"remove last", "[[agents]]\nkey='a'\n", set("agents", []doc{}), ""},
		{"remove separated", a + middle + env + b, removeA, middle + b},
		{"edit separated", a + middle + env + b, func(d doc) { d["agents"].([]doc)[0]["env"].(doc)["MODE"] = "new" }, a + middle + "[agents.env]\nMODE='new'\n" + b},
		{"interleaved", action + a + deep + env + b + second + other, reverse, action + b + other + deep + a + env + second},
		{"survivor", a + b, func(d doc) { removeA(d); d["agents"].([]doc)[0]["command"] = []string{"new"} }, strings.Replace(b, "['b']", "['new']", 1)},
		{"insert between", a + b, func(d doc) {
			rows := d["agents"].([]doc)
			if len(rows) == 2 {
				d["agents"] = []doc{rows[1], {"key": "c"}, rows[0]}
			}
		}, b + "[[agents]]\nkey = 'c'\n" + a},
		{"after multiline", action + second, func(d doc) { d["quick_actions"].([]doc)[1]["prompt"] = "new" }, action + strings.Replace(second, "'b'", "'new'", 1)},
		{"move multiline", action + second, func(d doc) {
			rows := d["quick_actions"].([]doc)
			if rows[0]["label"] == "A" {
				slices.Reverse(rows)
			}
		}, second + action},
		{"append after disabled", repo + pause + "\n" + middle, add, repo + pause + "[[repos]]\nname = 'd'\nowner = 'acme'\n\n" + middle},
		{"replace path", "[[repos]]\nrepo_path='acme/one'\nfuture=42\n", func(d doc) { d["repos"].([]doc)[0]["repo_path"] = "acme/two" }, "[[repos]]\nrepo_path='acme/two'\nfuture=42\n"},
		{"inline edit", "repos=[{Owner='a',Name='b',FutureKey=1,token_env='OLD'}]\n", func(d doc) { d["repos"].([]doc)[0]["token_env"] = "NEW" }, "repos=[{FutureKey = 1, Name = 'b', Owner = 'a', token_env = 'NEW'}]\n"},
		{"inline append", "repos=[{owner='a',name='b',future=1}]\n", add, "repos=[{future = 1, name = 'b', owner = 'a'}, {name = 'd', owner = 'acme'}]\n"},
		{"case sensitive", a + "env={MODE='a',mode='b'}\n", func(d doc) { d["agents"].([]doc)[0]["env"].(doc)["mode"] = "c" }, a + "env={MODE = 'a', mode = 'c'}\n"},
		{"mail sync", mail, func(d doc) { section(d, "mail")["accounts"].([]doc)[0]["sync"] = true }, strings.Replace(mail, "false", "true", 1)},
		{"chat filter", account, func(d doc) { section(d, "inline")["accounts"].([]doc)[0]["chats"] = []int{1, 2} }, account + "chats = [1, 2]\n"},
		{"remove filter", account + "chats=[1]\n", func(d doc) { delete(section(d, "inline")["accounts"].([]doc)[0], "chats") }, account},
		{"provider extension", provider + last, func(d doc) { section(d, "person.enrichment")["providers"].([]doc)[0]["enabled"] = true }, provider + "enabled = true\n" + last},
		{"remove provider", provider + last, func(d doc) {
			p := section(d, "person.enrichment")
			rows := p["providers"].([]doc)
			p["providers"] = rows[len(rows)-1:]
		}, last},
		{"list identity", "[[groups.members]]\nids=[1,2]\nx=1\n", func(d doc) { section(d, "groups")["members"].([]doc)[0]["x"] = 2 }, "[[groups.members]]\nids=[1,2]\nx=2\n"},
	})
}

func TestRefusal(t *testing.T) {
	data := []byte("[terminal]\nFont_Size=12\nfont_size=13\n")
	before := slices.Clone(data)
	out, err := configedit.Edit(data, rules, func(d doc) error { section(d, "terminal")["font_size"] = 14; return nil })
	require.ErrorContains(t, err, "terminal.font_size")
	assert.Nil(t, out)
	assert.Equal(t, before, data)
	stop := errors.New("stop")
	out, err = configedit.Edit(data, rules, func(doc) error { return stop })
	require.ErrorIs(t, err, stop)
	assert.Nil(t, out)
	out, err = configedit.Edit([]byte("[bad"), rules, func(doc) error { return nil })
	require.Error(t, err)
	assert.Nil(t, out)
}

func TestFolderRules(t *testing.T) {
	const base = "[sync]\nimap_skip_folders = "
	const comment = "[sync]\n# retained\nimap_skip_folders = "
	change := func(name string, folders ...string) func(doc) {
		return func(d doc) {
			m := section(d, "sync.imap_skip_folders")
			if folders == nil {
				delete(m, name)
			} else {
				m[name] = folders
			}
		}
	}
	check(t, []editCase{
		{"add", base + "{\n # retained\n other = ['Old, #1'] # another\n}\n", change("imap://example.test", "Junk"), "[sync]\n# retained\n# another\nimap_skip_folders = {'imap://example.test' = ['Junk'], other = ['Old, #1']}\n"},
		{"remove first", base + "{\n # retained\n a=['Old'], b=['Keep']\n}\n", change("a"), comment + "{b = ['Keep']}\n"},
		{"remove last", base + "{\n # retained\n a=['Keep'], b=['Old']\n}\n", change("b"), comment + "{a = ['Keep']}\n"},
		{"remove only", base + "{\n # retained\n a=['Old']\n}\n", change("a"), comment + "{}\n"},
		{"edit commented array", base + "{ a=[\n # retained\n 'Old'\n] }\n", change("a", "New"), comment + "{a = ['New']}\n"},
		{"remove commented array", base + "{ a=[\n # retained\n 'Old'\n] }\n", change("a"), comment + "{}\n"},
	})
}

func TestPreserveSpelling(t *testing.T) {
	const nested = "[vector.embeddings]\nmodel='local'\nquery_prefix=''\n[vector.embeddings.servers.local]\nmax_retries=0\n"
	const friction = "timezone = \"UTC\"\nseat_patterns = [\"sessions/{seat}/*\"]\n[friction.kata]\nauto_file = true\n"
	const repo = "[[Repos]]\r\nOwner='acme'\r\nName='one'\r\n"
	const first = "[[agents]] # disabled\nkey='old' # temporary\n"
	const last = "[[agents]]\nkey='new'\n"
	check(t, []editCase{
		{"nested vector", "[vector]\nenabled=false\n" + nested, set("vector.enabled", true), "[vector]\nenabled=true\n" + nested},
		{"nested friction", "[friction]\nenabled = false\n" + friction, set("friction.enabled", true), "[friction]\nenabled = true\n" + friction},
		{"dotted sibling", "Terminal.future=1\n", set("terminal.font_size", 14), "Terminal.future=1\nTerminal.font_size = 14\n"},
		{"inline duplicates", "web={Port=1,port=2,theme='x'}\n", set("web.theme", "y"), "web={Port = 1, port = 2, theme = 'y'}\n"},
		{"append matching case", repo, func(d doc) {
			rows := d["repos"].([]doc)
			if len(rows) == 1 {
				d["repos"] = append(rows, doc{"name": "two"})
			}
		}, repo + "[[Repos]]\r\nname = 'two'\r\n"},
		{"remove row comments", first + last, func(d doc) { rows := d["agents"].([]doc); d["agents"] = rows[len(rows)-1:] }, "# disabled\n# temporary\n" + last},
		{"nested array", "matrix = [[1,2],[3,4]]\n", func(d doc) { d["matrix"].([]any)[0].([]any)[0] = 5 }, "matrix = [[5, 2], [3, 4]]\n"},
	})
}

func TestInsertions(t *testing.T) {
	const mixed = "[[Agents]]\nKey='a'\n"
	check(t, []editCase{
		{"parent first", "", set("server", doc{"command": "new", "env": doc{"K": "v"}}), "[server]\ncommand = 'new'\n[server.env]\nK = 'v'\n"},
		{"no final newline", "[web]\ntheme = \"system\"", set("web.density", "compact"), "[web]\ntheme = \"system\"\ndensity = 'compact'"},
		{"no final newline on row", "port=1", set("agents", []doc{{"key": "a"}}), "port=1\n[[agents]]\nkey = 'a'"},
		{"mixed case parent", mixed, func(d doc) { d["agents"].([]doc)[0]["env"] = doc{"MODE": "new"} }, mixed + "[Agents.env]\nMODE = 'new'\n"},
		{"last dotted in row", mixed + "env.MODE='old'\n", func(d doc) { delete(section(d["agents"].([]doc)[0], "env"), "MODE") }, mixed},
	})
}

func TestDuplicateInAnotherRow(t *testing.T) {
	const a = "[[agents]]\nkey='a'\nPort=1\nport=2\n"
	const b = "[[agents]]\nkey='b'\nport=3\n"
	check(t, []editCase{
		{"change", a + b, func(d doc) { d["agents"].([]doc)[1]["port"] = 4 }, a + "[[agents]]\nkey='b'\nport=4\n"},
		{"remove", b + a, func(d doc) {
			rows := d["agents"].([]doc)
			d["agents"] = rows[len(rows)-1:]
		}, a},
		{"add", a, func(d doc) {
			rows := d["agents"].([]doc)
			if len(rows) == 1 {
				d["agents"] = append(rows, doc{"key": "b", "port": 3})
			}
		}, a + "[[agents]]\nkey = 'b'\nport = 3\n"},
	})
}

func TestValueEdits(t *testing.T) {
	const dates = "date = 1979-05-27, local = 1979-05-27T07:32:00, time = 07:32:00"
	const duplicate = "[[agents]]\nkey='a'\nPort=1\nport=2\n"
	check(t, []editCase{
		{"signed zero", "x=0.0\n", set("x", math.Copysign(0, -1)), "x=-0.0\n"},
		{"nan", "x=nan\ny=1\n", set("y", 2), "x=nan\ny=2\n"},
		{"nan in row", "[[agents]]\nkey=nan\nx=1\n", func(d doc) { d["agents"].([]doc)[0]["x"] = 2 }, "[[agents]]\nkey=nan\nx=2\n"},
		{"local values", "w={" + dates + ", title='a'}\n", set("w.title", "b"), "w={" + dates + ", title = 'b'}\n"},
		{"other row", duplicate + "[[agents]]\nkey='b'\nx=1\n", func(d doc) { d["agents"].([]doc)[1]["x"] = 2 }, duplicate + "[[agents]]\nkey='b'\nx=2\n"},
		{"sibling prefix", "[web]\nx=1\n[website]\nx=2\n", set("web", nil), "[website]\nx=2\n"},
		{"new key", "", func(d doc) {
			if d["agents"] == nil {
				set("agents.MyAgent.Token", "test")(d)
			}
		}, "[agents.myagent]\ntoken = 'test'\n"},
	})
	out, err := configedit.Edit([]byte(duplicate), rules, func(d doc) error {
		d["agents"].([]doc)[0]["port"] = 3
		return nil
	})
	require.ErrorContains(t, err, "agents.port")
	assert.Nil(t, out)
}

func TestChangeEveryRow(t *testing.T) {
	var input, want strings.Builder
	for i := range 100 {
		fmt.Fprintf(&input, "[[agents]]\nkey='agent%d'\nx = 0 # x\ny=0\n", i)
		fmt.Fprintf(&want, "[[agents]]\nkey='agent%d'\nx = 1 # x\ny=2\n", i)
	}
	check(t, []editCase{{"multiple settings", input.String(), func(d doc) {
		for _, row := range d["agents"].([]doc) {
			row["x"], row["y"] = 1, 2
		}
	}, want.String()}})
}

func TestAddSettingsAcrossTables(t *testing.T) {
	var input, want strings.Builder
	for i := range 100 {
		fmt.Fprintf(&input, "[service%d]\nports = [\n  80, # old\n] # ports\n", i)
		fmt.Fprintf(&want, "[service%d]\n# old\nports = [443] # ports\nenabled = true\nname = 'web'\n", i)
	}
	check(t, []editCase{{"update and insert", input.String(), func(d doc) {
		for _, v := range d {
			s := v.(doc)
			s["ports"], s["enabled"], s["name"] = []int{443}, true, "web"
		}
	}, want.String()}})
}

func TestInvalidUTF8(t *testing.T) {
	for _, row := range []doc{{"path": "/tmp/\xff"}, {"\xff": "value"}} {
		out, err := configedit.Edit(nil, rules, func(d doc) error {
			d["agents"] = []doc{row}
			return nil
		})
		require.ErrorContains(t, err, "UTF-8")
		assert.Nil(t, out)
	}
}

func TestRemoveTables(t *testing.T) {
	remove := func(n int) int {
		t.Helper()
		var input strings.Builder
		input.WriteString("[keep]\nx=1\n")
		for i := range n {
			fmt.Fprintf(&input, "[service%d.env]\nx=1\n", i)
		}
		visits := 0
		r := configedit.Rules{CaseSensitive: func(path []string) bool {
			if slices.Equal(path, []string{"keep"}) {
				visits++
			}
			return true
		}}
		out, err := configedit.Edit([]byte(input.String()), r, func(d doc) error {
			for i := range n {
				delete(d, fmt.Sprintf("service%d", i))
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, "[keep]\nx=1\n", string(out))
		return visits
	}
	assert.Equal(t, remove(1), remove(10))
}
