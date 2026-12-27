package notes

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/stretchr/testify/require"
)

func link(name, heading string) domain.Ref {
	return domain.Ref{How: domain.RefLink, Name: name, Heading: heading}
}

func embed(name, heading string) domain.Ref {
	return domain.Ref{How: domain.RefEmbed, Name: name, Heading: heading}
}

func refs(s string) []domain.Ref { return Parse([]byte(s)).Refs }

func TestParse_WikiLink(t *testing.T) {
	require.Equal(t, []domain.Ref{link("name", "")}, refs("see [[name]] and [[ name ]] again"))
	require.Equal(t, []domain.Ref{link("inner", "")}, refs("[[outer [[inner]]"))
	require.Empty(t, refs("[[]] [[ ]] [[no\nend]] [[open"))
	require.Empty(t, refs(`\[[not]] `))
}

func TestParse_WikiLinkWithFolder(t *testing.T) {
	require.Equal(t, []domain.Ref{link("folder/name", ""), link("root/name", "")}, refs("[[folder/name]] [[/root/name]]"))
}

func TestParse_Heading(t *testing.T) {
	require.Equal(t, []domain.Ref{link("name", "A heading")}, refs("[[name#A heading]]"))
	require.Empty(t, refs("[[#only a heading]]"), "a link to the note itself names no file")
}

func TestParse_BlockID(t *testing.T) {
	require.Equal(t, []domain.Ref{link("name", "^ab-1")}, refs("[[name#^ab-1]]\nA line ^ab-1"))
}

func TestParse_ShownText(t *testing.T) {
	require.Equal(t, []domain.Ref{link("name", ""), link("other", "h")}, refs("[[name|shown text]] | [[other#h\\|in a table]] |"))
}

func TestParse_Embed(t *testing.T) {
	require.Equal(t, []domain.Ref{embed("img.png", ""), embed("note", "h")}, refs("![[img.png|300]] ![[note#h]]"))
}

func TestParse_MarkdownLink(t *testing.T) {
	require.Equal(t, []domain.Ref{link("a/b.md", ""), link("my note.md", "Top"), link("x y.md", ""), link("t.md", ""), link("p(1).md", "")},
		refs(`[one](a/b.md) [two](my%20note.md#Top) [three](<x y.md>) [four](t.md "a title") [five](p(1).md)`))
	require.Equal(t, []domain.Ref{embed("pic.png", "")}, refs("![alt](pic.png)"))
	require.Empty(t, refs("[web](https://example.org/a) [mail](mailto:a@b) [here](#h) [host](//example.org) [no]( ) [open](a.md"))
	require.Empty(t, refs("no bracket before](a.md)"))
}

func TestParse_IgnoresCode(t *testing.T) {
	body := "`[[in code]]` and ``a ` [[two ticks]]``\n" +
		"```go\n[[fenced]] #fenced\n```\n" +
		"~~~\n[[tilde]]\n``` not the end\n[[still]]\n~~~~\n" +
		"> ```\n> [[quoted fence]]\n> ```\n" +
		"- item\n\n      ```\n      [[in a list]]\n      ```\n" +
		"a `span over\n[[two lines]] #no` b\n" +
		"one ` alone [[kept]]\n\n[[after]] `#not`\n````\n```\n[[never closed]]"
	got := Parse([]byte(body))
	require.Equal(t, []domain.Ref{link("kept", ""), link("after", "")}, got.Refs)
	require.Empty(t, got.Tags)
}

func TestParse_TagsAndFrontMatter(t *testing.T) {
	body := "\ufeff---\r\n" +
		"title: \"A \\\"quoted\\\" one\"\r\n" +
		"status: open # a comment\r\n" +
		"one: 'it''s'\r\n" +
		"count: 3\r\n" +
		"tags: [alpha, \"beta\", '#gamma']\r\n" +
		"nested:\r\n  a: 1\r\n" +
		"list:\r\n  - x\r\n" +
		"---\r\n" +
		"# A heading\r\n## Another\r\n#delta text #e/f-g_1 #123 #2026 x#no (#no) #Alpha [[p #inside]]\r\n\t#یک #cafe\u0301\r\n"
	got := Parse([]byte(body))
	require.Equal(t, map[string]string{"title": `A "quoted" one`, "status": "open", "one": "it's", "count": "3"}, got.Front)
	require.Equal(t, []string{"alpha", "beta", "gamma", "delta", "e/f-g_1", "یک", "cafe\u0301"}, got.Tags)
	require.Empty(t, got.Unread)

	require.Equal(t, []string{"a", "b"}, Parse([]byte("---\ntags:\n- a\n  - \"b\"\n---\n")).Tags)
	require.Equal(t, []string{"a", "b"}, Parse([]byte("---\ntags: a, b\n---\n")).Tags)
	unended := Parse([]byte("---\nkey: value\n[[x]]"))
	require.Empty(t, unended.Front, "without its end it is not front matter")
	require.Equal(t, []domain.Ref{link("x", "")}, unended.Refs)
	require.Empty(t, Parse([]byte("---\nk: [[x]]\n---\n")).Refs, "front matter is not read for links")
}

// An alias, an anchor, a tag or a block text of YAML is never followed: nothing can grow.
func TestParse_FrontMatter_NothingIsExpanded(t *testing.T) {
	got := Parse([]byte("---\na: &a [x, x, x]\nb: &b [*a, *a, *a]\nc: *b\nd: !!binary aGk=\ne: |\n  text\nf: kept\n<<: *a\n---\n"))
	require.Equal(t, map[string]string{"f": "kept"}, got.Front)
	require.Equal(t, []string{UnreadFront}, got.Unread)
}

func TestParse_Bounds(t *testing.T) {
	big := Parse([]byte("[[a]] #t " + strings.Repeat("x", MaxNote)))
	require.Equal(t, []string{UnreadBody}, big.Unread)
	require.Empty(t, big.Refs)
	require.Empty(t, big.Tags)

	var b strings.Builder
	for i := range MaxLinks + 5 {
		b.WriteString("[[n" + strconv.Itoa(i) + "]] [[n0]]\n")
	}
	got := Parse([]byte(b.String()))
	require.Len(t, got.Refs, MaxLinks)
	require.Equal(t, []string{UnreadLinks}, got.Unread)

	b.Reset()
	for i := range MaxTags + 5 {
		b.WriteString("#t" + strconv.Itoa(i) + " ")
	}
	got = Parse([]byte(b.String()))
	require.Len(t, got.Tags, MaxTags)
	require.Equal(t, []string{UnreadTags}, got.Unread)

	for text, unread := range map[string]string{
		"[[" + strings.Repeat("n", MaxName+1) + "]]":               UnreadLinks,
		"[[n#" + strings.Repeat("h", MaxHeading+1) + "]]":          UnreadLinks,
		"#" + strings.Repeat("t", MaxTag+1):                        UnreadTags,
		"---\nk: " + strings.Repeat("v", MaxValue+1) + "\n---\n":   UnreadFront,
		"---\n" + strings.Repeat("k", MaxKey+1) + ": v\n---\n":     UnreadFront,
		"---\nk: v\n#" + strings.Repeat("c", MaxFront) + "\n---\n": UnreadFront,
	} {
		got := Parse([]byte(text))
		require.Equal(t, []string{unread}, got.Unread, "%.20q", text)
		require.Empty(t, got.Refs)
		require.Empty(t, got.Tags)
		require.Empty(t, got.Front)
	}

	b.Reset()
	b.WriteString("---\n")
	for i := range MaxFrontKeys + 5 {
		b.WriteString("k" + strconv.Itoa(i) + ": v\n")
	}
	b.WriteString("---\n")
	got = Parse([]byte(b.String()))
	require.Len(t, got.Front, MaxFrontKeys)
	require.Equal(t, []string{UnreadFront}, got.Unread)

	// What is kept of one note is bounded as a whole, so that a commit of 100 notes stays a commit.
	b.Reset()
	for i := range MaxLinks {
		b.WriteString("[[" + strings.Repeat("<", 1000) + strconv.Itoa(i) + "]]\n")
	}
	got = Parse([]byte(b.String()))
	require.LessOrEqual(t, len(got.Refs), MaxSaid/6000+1)
	require.Equal(t, []string{UnreadLinks}, got.Unread)
}

// Texts made to make a parser go over the same bytes again and again. There is no time to assert here; with a
// parser that does so the test does not end.
func TestParse_Hostile(t *testing.T) {
	for _, unit := range []string{"[", "[[", "]]", "![[", "[[a", "](", "[](", "[](<", "[a](b \"", "`", "``a`", "#", " #1", "```\n", "> ",
		"---\n", "a:\n", "- ", "|", "\\", "%2", "[x](((((", "[[x]] ", "`` ` "} {
		for _, head := range []string{"", "---\n", "---\ntags:\n"} {
			body := head + strings.Repeat(unit, (MaxNote-len(head))/len(unit))
			check(t, Parse([]byte(body)))
		}
	}
	// Runs of backticks of every length, none of which closes.
	var b strings.Builder
	for i := 1; b.Len()+i < MaxNote; i++ {
		b.WriteString(strings.Repeat("`", i) + "x")
	}
	check(t, Parse([]byte(b.String())))
}

func check(t *testing.T, p Parsed) {
	t.Helper()
	require.LessOrEqual(t, len(p.Refs), MaxLinks)
	require.LessOrEqual(t, len(p.Tags), MaxTags)
	require.LessOrEqual(t, len(p.Front), MaxFrontKeys)
	for _, r := range p.Refs {
		require.True(t, r.To == "" && r.Name != "" && len(r.Name) <= MaxName && len(r.Heading) <= MaxHeading)
		require.True(t, utf8.ValidString(r.Name+r.Heading))
	}
	for _, v := range p.Tags {
		require.True(t, v != "" && len(v) <= MaxTag && utf8.ValidString(v))
	}
	for k, v := range p.Front {
		require.True(t, len(k) <= MaxKey && len(v) <= MaxValue && utf8.ValidString(k+v))
	}
}

var pieces = []string{"[", "]", "(", ")", "!", "#", "`", "|", "^", ":", " ", "\n", "-", "---\n", "tags", "a", "é", "ی", "\"", "'", "<", ">",
	"\\", "%", "&", "*", "{", "}", ",", "~", "\r", "\t", "/", ".", "\xff", "\x00", "https://"}

func TestParse_ManyRandomTexts(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		var b strings.Builder
		for range r.IntN(60) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		check(t, Parse([]byte(b.String())))
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"[[a#b|c]] ![[d]] [e](f.md) #g", "---\ntags: [x]\nk: v\n---\n```\n[[a]]\n```", "``` `` [[ ]( <", "\xff#\xfe[[\x00]]"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) { check(t, Parse(body)) })
}
