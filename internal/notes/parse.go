// Package notes reads what a note says: its links, tags and front matter.
//
// The text is whatever its writer put there. Every pass over it goes forward only, so that the time grows with the
// length alone, and everything that is kept has a bound. The front matter is not read with a YAML library: only
// top-level scalars and the list of tags are wanted, and a reader that follows no alias, anchor or tag cannot be made
// to grow what it reads.
package notes

import (
	"bytes"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
)

// The bounds of a parse.
const (
	MaxNote      = 4 << 20
	MaxLinks     = 1000
	MaxTags      = 200
	MaxName      = 1024
	MaxHeading   = 255
	MaxTag       = 100
	MaxFront     = 64 << 10
	MaxFrontKeys = 100
	MaxKey       = 100
	MaxValue     = 1000
	MaxSaid      = 128 << 10
)

// What a parse may leave unread.
const (
	UnreadBody  = "body"
	UnreadLinks = "links"
	UnreadTags  = "tags"
	UnreadFront = "front"
)

// Parsed is what a note says.
type Parsed struct {
	Refs   []domain.Ref
	Tags   []string
	Front  map[string]string
	Unread []string
}

// reading is one parse.
type reading struct {
	out   Parsed
	said  int // what is kept, as a commit would write it
	links map[domain.Ref]bool
	tags  map[string]bool // lower-cased
}

// Parse reads a note. What is past a bound is left out and named in Unread; a body over MaxNote is not read at all.
func Parse(body []byte) Parsed {
	r := &reading{links: map[domain.Ref]bool{}, tags: map[string]bool{}}
	if len(body) > MaxNote {
		r.unread(UnreadBody)
		return r.out
	}
	body = bytes.TrimPrefix(body, []byte("\ufeff"))
	r.text(r.frontMatter(body))
	slices.Sort(r.out.Unread)
	return r.out
}

func (r *reading) unread(what string) {
	if !slices.Contains(r.out.Unread, what) {
		r.out.Unread = append(r.out.Unread, what)
	}
}

// line gives the first line of b without its end, and what follows it.
func line(b []byte) (first, rest []byte) {
	first, rest, _ = bytes.Cut(b, []byte("\n"))
	return bytes.TrimRight(first, " \t\r"), rest
}

// frontMatter reads the block between two lines "---" at the start and gives what follows it.
func (r *reading) frontMatter(body []byte) []byte {
	first, rest := line(body)
	if string(first) != "---" {
		return body
	}
	for at := rest; len(at) > 0; {
		l, next := line(at)
		if string(l) == "---" {
			if n := len(rest) - len(at); n > MaxFront {
				r.unread(UnreadFront)
			} else {
				r.front(rest[:n])
			}
			return next
		}
		at = next
	}
	return body // without its end it is not front matter
}

// front reads the top level of the block: a key with a scalar value, and the tags.
func (r *reading) front(block []byte) {
	var lines []string
	for len(block) > 0 {
		var l []byte
		l, block = line(block)
		if t := bytes.TrimLeft(l, " \t"); len(t) > 0 && t[0] != '#' {
			lines = append(lines, string(l))
		}
	}
	nested := func(l string) bool { return l[0] == ' ' || l[0] == '\t' || l == "-" || strings.HasPrefix(l, "- ") }
	for i := 0; i < len(lines); {
		l := lines[i]
		i++
		// The lines that belong under this one.
		from := i
		for i < len(lines) && nested(lines[i]) {
			i++
		}
		under := lines[from:i]
		key, value, ok := pair(l)
		if !ok {
			r.unread(UnreadFront)
			continue
		}
		tags := key == "tags"
		switch {
		case value == "":
			if tags {
				for _, u := range under {
					if item, ok := strings.CutPrefix(strings.TrimLeft(u, " \t"), "- "); ok {
						r.scalarTag(strings.TrimSpace(item))
					}
				}
			}
		case strings.ContainsRune("&*!|>", rune(value[0])):
			r.unread(UnreadFront) // an anchor, an alias, a tag or a block text is not followed
		case value[0] == '[':
			inner, ok := strings.CutSuffix(value[1:], "]")
			if !ok {
				r.unread(UnreadFront)
			} else if tags {
				for item := range strings.SplitSeq(inner, ",") {
					r.scalarTag(strings.TrimSpace(item))
				}
			}
		case value[0] == '{':
		case len(under) > 0:
			r.unread(UnreadFront) // a value over several lines
		default:
			v, ok := scalar(value)
			if !ok {
				r.unread(UnreadFront)
				continue
			}
			r.field(key, v)
			if tags {
				for item := range strings.FieldsFuncSeq(v, func(c rune) bool { return c == ',' || unicode.IsSpace(c) }) {
					r.tag(item)
				}
			}
		}
	}
}

// pair splits "key: value".
func pair(l string) (key, value string, ok bool) {
	if l[0] == ' ' || l[0] == '\t' {
		return "", "", false
	}
	at := 0
	if l[0] == '"' || l[0] == '\'' {
		end := strings.IndexByte(l[1:], l[0])
		if end < 0 {
			return "", "", false
		}
		key, at = l[1:1+end], end+2
		if at >= len(l) || l[at] != ':' {
			return "", "", false
		}
	} else {
		for at < len(l) && (l[at] != ':' || at+1 < len(l) && l[at+1] != ' ' && l[at+1] != '\t') {
			at++
		}
		if at == len(l) {
			return "", "", false
		}
		key = strings.TrimSpace(l[:at])
	}
	value = strings.TrimSpace(l[at+1:])
	if strings.HasPrefix(value, "#") {
		value = ""
	}
	return key, value, key != ""
}

// scalar reads a value that stands on its line: quoted, or plain up to a comment.
func scalar(v string) (string, bool) {
	q := v[0]
	if q != '"' && q != '\'' {
		plain, _, _ := strings.Cut(v, " #")
		return strings.TrimSpace(plain), true
	}
	end := 1
	for ; end < len(v); end++ {
		if q == '"' && v[end] == '\\' {
			end++
			continue
		}
		if v[end] != q {
			continue
		}
		if q == '\'' && end+1 < len(v) && v[end+1] == q {
			end++
			continue
		}
		break
	}
	if end >= len(v) {
		return "", false
	}
	if rest := strings.TrimSpace(v[end+1:]); rest != "" && rest[0] != '#' {
		return "", false
	}
	if q == '\'' {
		return strings.ReplaceAll(v[1:end], "''", "'"), true
	}
	if s, err := strconv.Unquote(v[:end+1]); err == nil {
		return s, true
	}
	return v[1:end], true
}

// cost is about what a string takes where a commit writes it: some characters are written as six.
func cost(s string) int {
	n := len(s)
	for i := range len(s) {
		if c := s[i]; c < ' ' || c == '<' || c == '>' || c == '&' {
			n += 5
		} else if c == '"' || c == '\\' {
			n++
		}
	}
	return n
}

// keep takes room for n more, or says that there is none.
func (r *reading) keep(n int, what string) bool {
	if r.said+n > MaxSaid {
		r.unread(what)
		return false
	}
	r.said += n
	return true
}

func (r *reading) field(key, value string) {
	if !utf8.ValidString(key) || !utf8.ValidString(value) {
		r.unread(UnreadFront)
		return
	}
	if _, ok := r.out.Front[key]; ok {
		return
	}
	if len(key) > MaxKey || len(value) > MaxValue || len(r.out.Front) == MaxFrontKeys {
		r.unread(UnreadFront)
		return
	}
	if !r.keep(cost(key)+cost(value)+8, UnreadFront) {
		return
	}
	if r.out.Front == nil {
		r.out.Front = map[string]string{}
	}
	r.out.Front[key] = value
}

// scalarTag is a tag as an item of a list in the front matter.
func (r *reading) scalarTag(item string) {
	if item == "" {
		return
	}
	v, ok := scalar(item)
	if !ok || strings.ContainsRune("&*!|>[{", rune(item[0])) {
		r.unread(UnreadFront)
		return
	}
	r.tag(v)
}

func (r *reading) tag(t string) {
	t = strings.TrimPrefix(t, "#")
	if t == "" || !utf8.ValidString(t) || strings.ContainsFunc(t, unicode.IsControl) {
		return
	}
	if len(t) > MaxTag {
		r.unread(UnreadTags)
		return
	}
	low := strings.ToLower(t)
	if r.tags[low] {
		return
	}
	if len(r.out.Tags) == MaxTags {
		r.unread(UnreadTags)
		return
	}
	if r.keep(cost(t)+4, UnreadTags) {
		r.tags[low] = true
		r.out.Tags = append(r.out.Tags, t)
	}
}

func (r *reading) link(how, name, heading string) {
	name = strings.TrimLeft(strings.TrimSpace(name), "/")
	heading = strings.TrimSpace(heading)
	if name == "" || !utf8.ValidString(name) || !utf8.ValidString(heading) ||
		strings.ContainsFunc(name, unicode.IsControl) || strings.ContainsFunc(heading, unicode.IsControl) {
		return
	}
	if len(name) > MaxName || len(heading) > MaxHeading {
		r.unread(UnreadLinks)
		return
	}
	ref := domain.Ref{How: how, Name: name, Heading: heading}
	if r.links[ref] {
		return
	}
	if len(r.out.Refs) == MaxLinks {
		r.unread(UnreadLinks)
		return
	}
	if r.keep(cost(name)+cost(heading)+64, UnreadLinks) {
		r.links[ref] = true
		r.out.Refs = append(r.out.Refs, ref)
	}
}

// fence gives the character and the length of a code fence that a line begins with, and what follows it. A fence may
// stand in a quote or in a list.
func fence(l []byte) (c byte, n int, rest []byte) {
	for {
		l = bytes.TrimLeft(l, " \t")
		switch {
		case len(l) > 0 && l[0] == '>':
			l = l[1:]
		case itemMark(l) > 0:
			l = l[itemMark(l):]
		default:
			if len(l) < 3 || l[0] != '`' && l[0] != '~' {
				return 0, 0, nil
			}
			for n < len(l) && l[n] == l[0] {
				n++
			}
			if n < 3 {
				return 0, 0, nil
			}
			return l[0], n, l[n:]
		}
	}
}

// itemMark is the length of the mark of a list item that l begins with, or 0.
func itemMark(l []byte) int {
	i := 0
	for i < len(l) && i < 9 && l[i] >= '0' && l[i] <= '9' {
		i++
	}
	switch {
	case i == 0 && len(l) > 1 && (l[0] == '-' || l[0] == '*' || l[0] == '+') && l[1] == ' ':
		return 2
	case i > 0 && len(l) > i+1 && (l[i] == '.' || l[i] == ')') && l[i+1] == ' ':
		return i + 2
	}
	return 0
}

// text reads the body block by block; fenced code is passed over.
func (r *reading) text(body []byte) {
	var open byte // the character of the fence we are in
	length := 0
	start := -1 // where the block begins
	flush := func(end int) {
		if start >= 0 {
			r.inline(body[start:end])
			start = -1
		}
	}
	for at := 0; at < len(body); {
		l, rest := line(body[at:])
		next := len(body) - len(rest)
		c, n, after := fence(l)
		trimmed := bytes.TrimLeft(l, " \t>")
		switch {
		case open != 0:
			if c == open && n >= length && len(bytes.TrimSpace(after)) == 0 {
				open = 0
			}
		case c != 0 && !(c == '`' && bytes.IndexByte(after, '`') >= 0):
			flush(at)
			open, length = c, n
		case len(trimmed) == 0:
			flush(at)
		default:
			// A heading or a list item begins a block: a lone backtick does not reach past it.
			if trimmed[0] == '#' || itemMark(trimmed) > 0 {
				flush(at)
			}
			if start < 0 {
				start = at
			}
		}
		at = next
	}
	flush(len(body))
}

// inline reads one block: wiki links, Markdown links and tags, outside code spans.
func (r *reading) inline(s []byte) {
	// The starts of the runs of backticks, by length, so that the end of a span is found without searching again.
	var runs map[int][]int
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if runs == nil {
			runs = map[int][]int{}
		}
		runs[j-i] = append(runs[j-i], i)
		i = j
	}
	peek := func(i int) byte {
		if i >= 0 && i < len(s) {
			return s[i]
		}
		return 0
	}
	wiki, wikiHow, wikiTags := -1, "", 0
	var brackets []bool // the open "[": whether "!" stood before it
	for i := 0; i < len(s); {
		switch s[i] {
		case '\\':
			i += 2
			continue
		case '\n':
			wiki = -1
		case '`':
			j := i
			for j < len(s) && s[j] == '`' {
				j++
			}
			n := j - i
			ends := runs[n]
			for len(ends) > 0 && ends[0] <= i {
				ends = ends[1:]
			}
			runs[n] = ends
			if len(ends) > 0 {
				i, wiki = ends[0]+n, -1
			} else {
				i = j
			}
			continue
		case '[':
			how := domain.RefLink
			if peek(i-1) == '!' {
				how = domain.RefEmbed
			}
			if peek(i+1) == '[' && peek(i+2) != '[' {
				wiki, wikiHow, wikiTags = i+2, how, len(r.out.Tags)
				i += 2
				continue
			}
			brackets = append(brackets, how == domain.RefEmbed)
		case ']':
			if wiki >= 0 && peek(i+1) == ']' {
				// A "#" inside a link is a heading, not a tag.
				for _, t := range r.out.Tags[wikiTags:] {
					delete(r.tags, strings.ToLower(t))
				}
				r.out.Tags = r.out.Tags[:wikiTags]
				target, _, _ := bytes.Cut(s[wiki:i], []byte("|"))
				name, heading, _ := strings.Cut(strings.TrimSuffix(string(target), "\\"), "#")
				r.link(wikiHow, name, heading)
				wiki = -1
				i += 2
				continue
			}
			if len(brackets) == 0 {
				break
			}
			embed := brackets[len(brackets)-1]
			brackets = brackets[:len(brackets)-1]
			if peek(i+1) != '(' {
				break
			}
			if dest, end, ok := destination(s, i+2); ok {
				r.markdown(embed, dest)
				i = end
				continue
			}
		case '#':
			if p := peek(i - 1); i > 0 && p != ' ' && p != '\t' && p != '\n' && p != '\r' {
				break
			}
			j, letter := i+1, false
			for j < len(s) {
				c, size := utf8.DecodeRune(s[j:])
				if unicode.IsLetter(c) {
					letter = true
				} else if !unicode.IsDigit(c) && !unicode.IsMark(c) && c != '_' && c != '-' && c != '/' {
					break
				}
				j += size
			}
			if letter {
				r.tag(string(s[i+1 : j]))
			}
			i = j
			continue
		}
		i++
	}
}

// destination reads "target)" or "target "title")" from at, and gives where it ends. It never reads past the next
// "](", so that all the destinations of a block are read in one pass over it.
func destination(s []byte, at int) (dest []byte, end int, ok bool) {
	stop := func(i int) bool { return i >= len(s) || s[i] == '\n' || s[i] == ']' && i+1 < len(s) && s[i+1] == '(' }
	blank := func(i int) int {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		return i
	}
	i := blank(at)
	if i < len(s) && s[i] == '<' {
		j := i + 1
		for !stop(j) && s[j] != '>' {
			j++
		}
		if stop(j) {
			return nil, 0, false
		}
		dest, i = s[i+1:j], j+1
	} else {
		j, depth := i, 0
		for !stop(j) && s[j] != ' ' && s[j] != '\t' && (s[j] != ')' || depth > 0) {
			switch s[j] {
			case '(':
				depth++
			case ')':
				depth--
			}
			j++
		}
		dest, i = s[i:j], j
	}
	i = blank(i)
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		j := i + 1
		for !stop(j) && s[j] != s[i] {
			j++
		}
		if stop(j) {
			return nil, 0, false
		}
		i = blank(j + 1)
	}
	if i >= len(s) || s[i] != ')' {
		return nil, 0, false
	}
	return dest, i + 1, true
}

// markdown takes a destination that is a path: not one with a scheme, a host or a heading alone.
func (r *reading) markdown(embed bool, dest []byte) {
	if len(dest) == 0 || dest[0] == '#' || bytes.HasPrefix(dest, []byte("//")) || scheme(dest) {
		return
	}
	if len(dest) > 3*(MaxName+MaxHeading) {
		r.unread(UnreadLinks)
		return
	}
	name, heading, _ := strings.Cut(string(dest), "#")
	if v, err := url.PathUnescape(name); err == nil {
		name = v
	}
	if v, err := url.PathUnescape(heading); err == nil {
		heading = v
	}
	how := domain.RefLink
	if embed {
		how = domain.RefEmbed
	}
	r.link(how, name, heading)
}

func scheme(d []byte) bool {
	for i, c := range d {
		switch {
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'):
		default:
			return i > 0 && c == ':'
		}
	}
	return false
}
