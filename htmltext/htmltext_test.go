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
		{"ticket card", "<p>CPU < 5%</p><table><tr><th>Host<th>Load<tr><td>web<td>4%</table>", "CPU < 5%\n\nHost\tLoad\nweb\t4%"},
		{"characters", " &amp; &#65; &#x42;&nbsp; \n&nbsp;<b>un</b>do ", "& A B undo"},
		{"blocks", "one<br>two<br><br><br>three", "one\ntwo\n\nthree"},
		{"nested quotes", "reply<blockquote>one<blockquote>two<br>three</blockquote>four</blockquote>end", "reply\n> one\n> > two\n> > three\n> four\nend"},
		{"quoted paragraphs", "<blockquote><p>one</p><p>two</p></blockquote>", "> one\n> \n> two"},
		{"quoted paragraph boundaries", "before<blockquote><p>one</p></blockquote>after", "before\n\n> one\n\nafter"},
		{"quoted leading breaks", "<blockquote><pre><br>old</pre></blockquote>", "> \n> old"},
		{"empty quote", "one<blockquote> </blockquote>two", "one\ntwo"},
		{"cells", "<table><tr><td><p>a</p><p>b</p></td> <td><p>c</p></td></tr></table>", "a\n\nb\tc"},
		{"quoted cell", "<table><tr><td><blockquote>old</blockquote><td>new</table>", "> old\nnew"},
		{"cell ending in quote", "<table><tr><td>a<blockquote>b</blockquote><td>c<td>d</table>", "a\n> b\nc\td"},
		{"cell ending after quote", "<table><tr><td><blockquote>a</blockquote>b<td>c</table>", "> a\nb\tc"},
		{"quoted table cells", "<blockquote><table><tr><td><p>a</p><p>b</p><td><blockquote>c</blockquote><td>d</table></blockquote>", "> a\n> \n> b\t> c\n> d"},
		{"quoted cell breaks", "<blockquote><table><tr><td><pre><br>a<br></pre><td>b</table></blockquote>", "> \n> a\n> \tb"},
		{"empty cells", "<table><tr><td><td>B<td><td>D<tr><td><td>E</table>", "\tB\t\tD\n\tE"},
		{"row edges", "<table><tr><td><p>A</p><tr><td>B<td></table>after", "A\nB\nafter"},
		{"nested table", "<table><tr><td>A<td><table><tr><td>B<td>C<tr><td>D<td>E</table><td>F</table>", "A\tB\tC\nD\tE\tF"},
		{"pre", "<pre>\r\n  a\n\n\tb &lt; c  </pre>", "  a\n\n\tb < c  "},
		{"hidden", "<p hidden>a<p style='display:none'>b", "a\n\nb"},
		{"pre breaks", "<pre>a<br><br><br>b<br></pre>", "a\n\n\nb\n"},
		{"HTML custom tags", "<desc>a</desc><annotation>b</annotation>", "ab"},
		{"SVG metadata", "<svg><desc>a</desc><defs><text>b</text></defs><metadata>internal document ID</metadata><symbol>hidden</symbol><text>Sales</text></svg>", "Sales"},
		{"MathML metadata", "<math><annotation>a</annotation><annotation-xml>hidden</annotation-xml><mi>b</mi></math>", "b"},
		{"SVG script", "<svg><script><![CDATA[let s = '<script>';]]></script><text>ok</text></svg>", "ok"},
		{"image", "<img alt='50% off &amp; more'>", "50% off & more"},
		{"links off", "<a href='https://example.org'>words</a>", "words"},
		{"plaintext", "a<plaintext>b", "a\nb"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := htmltext.Convert(tt.source, htmltext.Options{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBlocks(t *testing.T) {
	for tag := range strings.FieldsSeq("center summary details option menu legend dialog hgroup dir optgroup search listing xmp li") {
		t.Run(tag, func(t *testing.T) {
			source := "a<" + tag + ">b</" + tag + ">c"
			got, err := htmltext.Convert(source, htmltext.Options{})
			require.NoError(t, err)
			assert.Equal(t, "a\nb\nc", got)
		})
	}
}

func TestExcluded(t *testing.T) {
	for tag := range strings.FieldsSeq("script style title template noscript iframe noembed noframes rp audio video datalist") {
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
		{"quoted table", "<blockquote><table><tr><th>Site<th>Count<tr><td><a href='https://example.org'>Home</a><td>2</table></blockquote>", "> Site\tCount\n> Home (https://example.org)\t2"},
		{"quoted empty link", "<blockquote><pre><a href='https://example.org'><br></a></pre></blockquote>", "> \n>  https://example.org"},
		{"quoted address", "<a href='https://example.org'><blockquote>https://example.org</blockquote></a>", "> https://example.org"},
		{"paragraph", "<a href='https://example.org'><p>Read</p></a><p>Next</p>", "Read (https://example.org)\n\nNext"},
		{"label", "<a href='https://example.org?a=1&amp;b=2'>site</a>", "site (https://example.org?a=1&b=2)"},
		{"same", "<a href='http://example.org'> http://example.org </a>", "http://example.org"},
		{"email with control character", "<a href='mailto:alice%40example.org%0Aextra'>Alice</a>", "Alice"},
		{"encoded email", "<a href='mailto:a%40b.com'></a>", "a@b.com"},
		{"script", "<a href='javascript:alert(1)'>words</a>", "words"},
		{"credentials", "<a href='https://user@example.org'>words</a>", "words"},
		{"no host", "<a href='https:///path'>words</a>", "words"},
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
