package htmltext_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/htmltext"
)

func TestConvert(t *testing.T) {
	for _, tt := range []struct{ name, source, want string }{
		{"ticket card", "<p>CPU < 5%</p><style>p{}</style><table><tr><th>Host<th>Load<tr><td>web<td>4%</table><script>alert()</script>", "CPU < 5%\n\nHost\tLoad\nweb\t4%"},
		{"comparison", "CPU < 5% and memory > 90%", "CPU < 5% and memory > 90%"},
		{"characters", " &amp; &#65; &#x42;&nbsp; \n&nbsp;<b>un</b>do ", "& A B undo"},
		{"blocks", "<h2>Title</h2><div>one<br>two<br><br><br>three</div><ul><li>a<li>b</ul>", "Title\none\ntwo\n\nthree\na\nb"},
		{"paragraphs", "<p>first<p>second", "first\n\nsecond"},
		{"cells", "<table><tr><td><p>a</p><p>b</p></td> <td><p>c</p></td></tr></table>", "a\n\nb\tc"},
		{"empty cells", "<table><tr><td><td>B<td><td>D<tr><td><td>E</table>", "\tB\t\tD\n\tE"},
		{"row edges", "<table><tr><td><p>A</p><tr><td>B<td></table>after", "A\nB\nafter"},
		{"empty nested table", "<table><tr><td>A<td><table><tr><td></td></tr></table><td>C</table>", "A\t\tC"},
		{"nested table", "<table><tr><td>A<td><table><tr><td>B<td>C<tr><td>D<td>E</table><td>F</table>", "A\tB\tC\nD\tE\tF"},
		{"pre", "<pre>\r\n  a\n\n\tb &lt; c  </pre>", "  a\n\n\tb < c  "},
		{"head", "<head><title>Title</title><!-- comment --><body>body", "body"},
		{"nested template", "<template>a<template>b</template>c</template>d", "d"},
		{"hidden", "<p hidden>a<p style='display:none'>b", "a\n\nb"},
		{"pre breaks", "<pre>a<br><br><br>b<br></pre>", "a\n\n\nb\n"},
		{"end break", "a</br>b", "a\nb"},
		{"HTML custom tags", "<desc>a</desc><annotation>b</annotation>", "ab"},
		{"SVG document ID", "<svg><metadata>internal document ID</metadata><text>Sales</text></svg>", "Sales"},
		{"SVG metadata", "<svg><desc>a</desc><defs><text>b</text></defs><text>c</text></svg>", "c"},
		{"MathML metadata", "<math><annotation>a</annotation><mi>b</mi></math>", "b"},
		{"SVG script", "<svg><script><![CDATA[let s = '<script>';]]></script><text>ok</text></svg>", "ok"},
		{"SVG CDATA", "<svg><text><![CDATA[a < b]]></text></svg>", "a < b"},
		{"image", "<img alt='50% off &amp; more'>", "50% off & more"},
		{"foreign title", "<svg><title/><text>label</text></svg>after", "labelafter"},
		{"foreign annotation", "<math><annotation/></math>after", "after"},
		{"slash in HTML", "<template/>hidden</template>visible", "visible"},
		{"links off", "<a href='https://example.org'>words</a>", "words"},
		{"SVG breakout", "<svg><p>before</p><script>let s = '<script>';</script>after", "before\n\nafter"},
		{"SVG implicit close", "<svg><desc>x</svg>after", "after"},
		{"HTML script in SVG", "<svg><foreignObject><script/>code</script>words</foreignObject></svg>", "words"},
		{"SVG symbol", "<svg><symbol>hidden</symbol><text>visible</text></svg>", "visible"},
		{"MathML annotation XML", "<math><annotation-xml>hidden</annotation-xml><mi>x</mi></math>", "x"},
		{"plaintext", "a<plaintext>b", "a\nb"},
		{"media fallback", "a<audio>No audio</audio><video><p>No video</p></video>b", "ab"},
		{"datalist", "a<datalist><option>Red</option><option>Blue</option></datalist>b", "ab"},
		{"SVG row", "<svg><tr><text>Sales</text></tr></svg>", "Sales"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := htmltext.Convert(tt.source, htmltext.Options{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBlocks(t *testing.T) {
	for tag := range strings.FieldsSeq("center summary details option menu legend dialog hgroup dir optgroup search listing xmp") {
		t.Run(tag, func(t *testing.T) {
			source := "a<" + tag + ">b</" + tag + ">c"
			got, err := htmltext.Convert(source, htmltext.Options{})
			require.NoError(t, err)
			assert.Equal(t, "a\nb\nc", got)
		})
	}
}

func TestExcluded(t *testing.T) {
	for tag := range strings.FieldsSeq("script style title template noscript iframe noembed noframes rp") {
		t.Run(tag, func(t *testing.T) {
			source := "a<" + tag + ">hidden</" + tag + ">b"
			got, err := htmltext.Convert(source, htmltext.Options{})
			require.NoError(t, err)
			assert.Equal(t, "ab", got)
		})
	}
}

func TestKeepLinks(t *testing.T) {
	for _, tt := range []struct{ name, source, want string }{
		{"paragraph", "<a href='https://example.org'><p>Read</p></a><p>Next</p>", "Read (https://example.org)\n\nNext"},
		{"label", "<a href='https://example.org?a=1&amp;b=2'>site</a>", "site (https://example.org?a=1&b=2)"},
		{"same", "<a href='http://example.org'> http://example.org </a>", "http://example.org"},
		{"empty", "<a href='https://example.org'></a>", "https://example.org"},
		{"email with control character", "<a href='mailto:alice%40example.org%0Aextra'>Alice</a>", "Alice"},
		{"encoded email", "<a href='mailto:a%40b.com'></a>", "a@b.com"},
		{"email", "<a href='mailto:a@example.org'>email</a>", "email (a@example.org)"},
		{"script", "<a href='javascript:alert(1)'>words</a>", "words"},
		{"attachment", "<a href='cid:part'>words</a>", "words"},
		{"credentials", "<a href='https://user@example.org'>words</a>", "words"},
		{"no host", "<a href='https:///path'>words</a>", "words"},
		{"unclosed", "<a href='http://a'>one <a href='http://b'>two", "one (http://a) two (http://b)"},
		{"icon links", "<a href='https://a.example'></a><a href='https://b.example'></a>Unsubscribe", "https://a.example https://b.example Unsubscribe"},
		{"wrapped address", "<a href=' https://exam\t\r\nple.org/a\nb '>site</a>", "site (https://example.org/ab)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := htmltext.Convert(tt.source, htmltext.Options{KeepLinks: true})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDepthLimit(t *testing.T) {
	_, err := htmltext.Convert(strings.Repeat("<div>", 600), htmltext.Options{})
	require.Error(t, err)
}
