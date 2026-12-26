package htmltext_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/htmltext"
)

func TestConvert(t *testing.T) {
	const svg = "<svg><desc><template></template></desc></svg>"
	tenMarks := strings.Repeat("> ", 10)
	fourQuotes := strings.Repeat("<blockquote>", 4)
	for _, tt := range []struct{ name, source, want string }{
		{"SVG labels", "<svg><text>Revenue</text><text>Churn</text></svg>", "Revenue Churn"},
		{"empty SVG label", "un<svg><text/></svg>do", "undo"},
		{"SVG label with only a title", "un<svg><text><title>Hint</title></text></svg>do", "undo"},
		{"SVG label in pre", "<pre>Total: <svg><text>5</text></svg> ok</pre>", "Total:  5  ok"},
		{"adjacent SVG labels in pre", "<pre>  <svg><text>Revenue</text><text>Churn</text></svg>  </pre>", "   Revenue Churn   "},
		{"SVG label spans", "<svg><text><tspan>Rev</tspan><tspan>enue</tspan></text></svg>", "Revenue"},
		{"HTML text tags", "<text>Rev</text><text>enue</text>", "Revenue"},
		{"custom template element", "<x-template>visible</x-template>", "visible"},
		{"template before unfinished comment", "<p>a</p><template><p>secret</template><p>ok</p><!-- unclosed", "a\n\nok"},
		{"literal applet example", svg + "<p>&lt;applet data-htmltext-example&gt;</p>", "<applet data-htmltext-example>"},
		{"literal template in textarea", svg + "<textarea><Template></template></textarea>", "<Template></template>"},
		{"literal template in alt", svg + `<img alt="<template>">`, "<template>"},
		{"literal template in plaintext", svg + "<plaintext><template>", "<template>"},
		{"block in paragraph template", "<p>one<template><div>secret</div></template>two</p>" + svg, "onetwo"},
		{"ticket card", "<p>CPU < 5%</p><table><tr><th>Host<th>Load<tr><td>web<td>4%</table>", "CPU < 5%\n\nHost\tLoad\nweb\t4%"},
		{"characters", " &amp; &#65; &#x42;&nbsp; \n&nbsp;<b>un</b>do ", "& A B undo"},
		{"blocks", "one<br>two<br><br><br>three", "one\ntwo\n\nthree"},
		{"nested quotes", "reply<blockquote>one<blockquote>two<br>three</blockquote>four</blockquote>end", "reply\n> one\n> > two\n> > three\n> four\nend"},
		{"quoted paragraphs", "before<blockquote><p>one</p><p>two</p></blockquote>after", "before\n\n> one\n> \n> two\n\nafter"},
		{"quoted leading breaks", "<blockquote><pre><br>old</pre></blockquote>", "> \n> old"},
		{"empty quote", "one<blockquote> </blockquote>two", "one\ntwo"},
		{"deep quotes", strings.Repeat("<blockquote>", 500) + "a<br>b", tenMarks + "a\n" + tenMarks + "b"},
		{"closing deep quotes", strings.Repeat("<blockquote>", 12) + "in" + strings.Repeat("</blockquote>", 11) + "mid</blockquote>out", tenMarks + "in\n> mid\nout"},
		{"deep quotes across tables", strings.Repeat(fourQuotes+"<table><tr><td>", 2) + fourQuotes + "c", tenMarks + "c"},
		{"cells", "<table><tr><td><p>a</p><p>b</p></td> <td><p>c</p></td></tr></table>", "a\n\nb\tc"},
		{"quoted table cells", "<blockquote><table><tr><td><blockquote>c</blockquote><td><p>a</p><p>b</p></table></blockquote>", "> > c\ta\n> \n> b"},
		{"empty cells", "<table><tr><td><td>B<td><td>D<tr><td><td>E</table>", "\tB\t\tD\n\tE"},
		{"preformatted cell", "<table><tr><td><pre>x&#9;</pre></td></tr></table>", "x\t"},
		{"row edges", "<table><tr><td><p>A</p><tr><td>B<td></table>after", "A\nB\nafter"},
		{"nested table", "<table><tr><td>A<td><table><tr><td>B<td>C<tr><td>D<td>E</table><td>F</table>", "A\tB\tC\nD\tE\tF"},
		{"pre", "<pre>\r\n  a\n\n\tb &lt; c  </pre>", "  a\n\n\tb < c  "},
		{"hidden", "<p hidden>a<p style='display:none'>b", "a\n\nb"},
		{"pre breaks", "<pre>a<br><br><br>b<br></pre>", "a\n\n\nb\n"},
		{"HTML custom tags", "<desc>a</desc><annotation>b</annotation>", "ab"},
		{"SVG metadata", "<svg><desc>a</desc><defs><text>b</text></defs><metadata>internal document ID</metadata><symbol>hidden</symbol><text>Sales</text></svg>", "Sales"},
		{"MathML metadata", "<math><annotation>a</annotation><annotation-xml>hidden</annotation-xml><mi>b</mi></math>", "b"},
		{"SVG script", "<svg><script><![CDATA[let s = '<script>';]]></script><text>ok</text></svg>", "ok"},
		{"SVG foreignObject template", "<svg><foreignObject><template></template></foreignObject></svg><p>after</p>", "after"},
		{"SVG desc template", "<svg><desc><template>hidden</template></desc></svg><p>after</p>", "after"},
		{"self-closing SVG style before second SVG", "<svg><style/></svg><svg><desc><template></template></desc></svg><p>after</p>", "after"},
		{"direct SVG template", "<svg><template><p>visible</p></template></svg><p>after</p>", "visible\n\nafter"},
		{"direct MathML template", "<math><template><p>visible</p></template></math><p>after</p>", "visible\n\nafter"},
		{"self-closing script before template", "<svg><desc><script href='a.js'/><template></template></desc></svg><p>after</p>", ""},
		{"self-closing style before template", "<svg><desc><style/><template></template></desc></svg><p>after</p>", ""},
		{"self-closing title before template", "<svg><desc><title/><template></template></desc></svg><p>after</p>", ""},
		{"SVG CDATA inside template", "<svg><foreignObject><template><svg><![CDATA[></template>secret]]></svg></template></foreignObject></svg><p>after</p>", "after"},
		{"nested SVG template", "<svg><foreignObject><svg><template><p>visible</p></template></svg></foreignObject></svg><p>after</p>", "visible\n\nafter"},
		{"HTML title after SVG breakout", "<svg></p><title><template></title><p>keep</p></template><p>after</p>", "keep\n\nafter"},
		{"self-closing script with end tag", "<svg><foreignObject><script/>secret()</script><template></template></foreignObject></svg><p>after</p>", "after"},
		{"template text in HTML title", "<svg><foreignObject><title><template></title><template></template></foreignObject></svg><p>after</p>", "after"},
		{"CDATA opener in template", "<svg><foreignObject><template><![CDATA[bogus></template></foreignObject></svg><p>after</p>", "after"},
		{"MathML mi template", "<math><mi>x<template>hidden</template>y</mi></math><p>after</p>", "xy\n\nafter"},
		{"MathML annotation template", `<math><annotation-xml encoding="text/html"><template></template></annotation-xml></math><p>after</p>`, "after"},
		{"nested templates", "<svg><foreignObject>one<TEMPLATE><template>hidden</template>hidden</TEMPLATE> two</foreignObject></svg><p>after</p>", "one two\n\nafter"},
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
		{"quoted label ending in newline", "<blockquote><pre><a href='https://example.org'>Home\n</a></pre></blockquote>", "> Home\n>  (https://example.org)"},
		{"quoted blank label", "<blockquote><pre><a href='https://example.org'> </a></pre></blockquote>", ">   https://example.org"},
		{"quoted table", "<blockquote><table><tr><th>Site<th>Count<tr><td><a href='https://example.org'>Home</a><td>2</table></blockquote>", "> Site\tCount\n> Home (https://example.org)\t2"},
		{"quoted address after a paragraph", "<blockquote><p>See</p><p><a href='https://example.org'>https://example.org</a></p></blockquote>", "> See\n> \n> https://example.org"},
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
