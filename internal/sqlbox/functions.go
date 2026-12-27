package sqlbox

import (
	"bytes"
	"context"
	"unicode/utf8"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// SQLite looks at the clock between the steps of a statement, not inside a function. The functions here take the
// place of those built-in ones whose work grows with the product of two lengths. They look at the clock themselves.

// watch counts the work of one call.
type watch struct {
	ctx  context.Context
	left int
}

// between is how many bytes may be looked at between two looks at the clock: well under a millisecond.
const between = 1 << 18

// over takes n bytes of work and says whether the time is over.
func (w *watch) over(n int) bool {
	if w.left -= n + 1; w.left > 0 {
		return false
	}
	w.left = between
	return w.ctx.Err() != nil
}

const pure = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS

// replaceFunctions registers them; a value is at most longest bytes.
func replaceFunctions(c *sqlite3.Conn, longest int) error {
	add := func(name string, args int, f func(w *watch, ctx sqlite3.Context, a []sqlite3.Value)) error {
		return c.CreateFunction(name, args, pure, func(ctx sqlite3.Context, a ...sqlite3.Value) {
			f(&watch{c.GetInterrupt(), between}, ctx, a)
		})
	}
	// null answers NULL if one of the values is.
	null := func(ctx sqlite3.Context, a ...sqlite3.Value) bool {
		for _, v := range a {
			if v.Type() == sqlite3.NULL {
				ctx.ResultNull()
				return true
			}
		}
		return false
	}
	stopped := func(ctx sqlite3.Context) { ctx.ResultError(sqlite3.INTERRUPT) }
	trim := func(name string, left, right bool) error {
		f := func(w *watch, ctx sqlite3.Context, a []sqlite3.Value) {
			if null(ctx, a...) {
				return
			}
			set := spaces
			if len(a) == 2 {
				var ok bool
				if set, ok = charsOf(w, a[1].RawText()); !ok {
					stopped(ctx)
					return
				}
			}
			out, ok := trimmed(w, a[0].RawText(), set, left, right)
			if !ok {
				stopped(ctx)
				return
			}
			ctx.ResultText(string(out))
		}
		if err := add(name, 1, f); err != nil {
			return err
		}
		return add(name, 2, f)
	}
	like := func(name string, args int, r rules) error {
		return add(name, args, func(w *watch, ctx sqlite3.Context, a []sqlite3.Value) {
			if a[0].Type() == sqlite3.BLOB || a[1].Type() == sqlite3.BLOB {
				ctx.ResultBool(false)
				return
			}
			r := r
			if len(a) == 3 {
				if null(ctx, a[2]) {
					return
				}
				e := a[2].RawText()
				c, n := utf8.DecodeRune(e)
				if len(e) == 0 || n != len(e) {
					ctx.ResultError(sqlite3.ERROR)
					return
				}
				r.escape = c
			}
			if null(ctx, a[:2]...) {
				return
			}
			yes, ok := matches(w, a[0].RawText(), a[1].RawText(), r)
			if !ok {
				stopped(ctx)
				return
			}
			ctx.ResultBool(yes)
		})
	}
	for _, err := range []error{
		add("instr", 2, func(w *watch, ctx sqlite3.Context, a []sqlite3.Value) {
			if null(ctx, a...) {
				return
			}
			text := a[0].Type() != sqlite3.BLOB || a[1].Type() != sqlite3.BLOB
			read := sqlite3.Value.RawText
			if !text {
				read = sqlite3.Value.RawBlob
			}
			in, find := read(a[0]), read(a[1])
			at, ok := index(w, in, find)
			switch {
			case !ok:
				stopped(ctx)
			case at < 0:
				ctx.ResultInt(0)
			case text:
				ctx.ResultInt(utf8.RuneCount(in[:at]) + 1)
			default:
				ctx.ResultInt(at + 1)
			}
		}),
		add("replace", 3, func(w *watch, ctx sqlite3.Context, a []sqlite3.Value) {
			if null(ctx, a[:2]...) {
				return
			}
			if len(a[1].RawText()) == 0 {
				ctx.ResultRawText(a[0].RawText())
				return
			}
			if null(ctx, a[2]) {
				return
			}
			out, state := replaced(w, a[0].RawText(), a[1].RawText(), a[2].RawText(), longest)
			switch state {
			case timeOver:
				stopped(ctx)
			case tooLong:
				ctx.ResultError(sqlite3.TOOBIG)
			default:
				ctx.ResultText(string(out))
			}
		}),
		trim("trim", true, true), trim("ltrim", true, false), trim("rtrim", false, true),
		like("like", 2, likeRules), like("like", 3, likeRules), like("glob", 2, globRules),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

// index is where find begins in s, or -1; ok is false when the time ended first.
func index(w *watch, s, find []byte) (at int, ok bool) {
	if len(find) == 0 {
		return 0, true
	}
	const step = 4 << 10
	for from := 0; from+len(find) <= len(s); {
		// The next place where it can begin, looked for a part at a time.
		last := min(from+step, len(s)-len(find)+1)
		i := bytes.IndexByte(s[from:last], find[0])
		if i < 0 {
			if w.over(last - from) {
				return 0, false
			}
			from = last
			continue
		}
		from += i
		n := 0
		for n < len(find) {
			part := min(step, len(find)-n)
			same := bytes.Equal(s[from+n:from+n+part], find[n:n+part])
			if w.over(part + i) {
				return 0, false
			}
			if !same {
				break
			}
			n, i = n+part, 0
		}
		if n == len(find) {
			return from, true
		}
		from++
	}
	return -1, true
}

type replacing int

const (
	replacedAll replacing = iota
	timeOver
	tooLong
)

func replaced(w *watch, s, find, with []byte, longest int) ([]byte, replacing) {
	if len(find) == 0 {
		return s, replacedAll
	}
	// Counted first, so that the answer is made once, in its length.
	n := 0
	for rest := s; ; n++ {
		at, ok := index(w, rest, find)
		if !ok {
			return nil, timeOver
		}
		if at < 0 {
			break
		}
		rest = rest[at+len(find):]
	}
	size := len(s) + n*(len(with)-len(find))
	switch {
	case n == 0:
		return s, replacedAll
	case size > longest:
		return nil, tooLong
	}
	out := make([]byte, 0, size)
	for ; n > 0; n-- {
		at, ok := index(w, s, find)
		if !ok {
			return nil, timeOver
		}
		out = append(append(out, s[:at]...), with...)
		s = s[at+len(find):]
	}
	return append(out, s...), replacedAll
}

// chars is a set of characters. Bytes that are no UTF-8 stand for themselves.
type chars struct {
	low   [4]uint64 // the characters below 256, and at 128 and above also
	wrong [4]uint64 // bytes that are no character
	high  []uint64  // made for the first character that needs it
}

var spaces = func() *chars { c := &chars{}; c.add([]byte(" ")); return c }()

func (c *chars) add(s []byte) int {
	r, n := utf8.DecodeRune(s)
	switch {
	case r == utf8.RuneError && n == 1:
		c.wrong[s[0]/64] |= 1 << (s[0] % 64)
	case r < 256:
		c.low[r/64] |= 1 << (r % 64)
	default:
		if c.high == nil {
			c.high = make([]uint64, (utf8.MaxRune+64)/64)
		}
		c.high[r/64] |= 1 << (r % 64)
	}
	return n
}

func (c *chars) has(r rune, n int, first byte) bool {
	switch {
	case r == utf8.RuneError && n == 1:
		return c.wrong[first/64]&(1<<(first%64)) != 0
	case r < 256:
		return c.low[r/64]&(1<<(r%64)) != 0
	}
	return c.high != nil && c.high[r/64]&(1<<(r%64)) != 0
}

func charsOf(w *watch, s []byte) (*chars, bool) {
	c := &chars{}
	for len(s) > 0 {
		n := c.add(s)
		if w.over(n) {
			return nil, false
		}
		s = s[n:]
	}
	return c, true
}

func trimmed(w *watch, s []byte, set *chars, left, right bool) ([]byte, bool) {
	for left && len(s) > 0 {
		r, n := utf8.DecodeRune(s)
		if !set.has(r, n, s[0]) {
			break
		}
		if w.over(n) {
			return nil, false
		}
		s = s[n:]
	}
	for right && len(s) > 0 {
		r, n := utf8.DecodeLastRune(s)
		if !set.has(r, n, s[len(s)-1]) {
			break
		}
		if w.over(n) {
			return nil, false
		}
		s = s[:len(s)-n]
	}
	return s, true
}

// rules is what the signs of a pattern mean.
type rules struct {
	many, one rune
	sets      bool // [a-z] is one character of a set
	fold      bool // A and a are one, as SQLite has it: only among the letters of ASCII
	escape    rune // 0 is none
}

var (
	likeRules = rules{many: '%', one: '_', fold: true}
	globRules = rules{many: '*', one: '?', sets: true}
)

func lower(r rune) rune {
	if 'A' <= r && r <= 'Z' {
		return r + 'a' - 'A'
	}
	return r
}

// matches says whether all of s is what pattern describes. Only the last sign for "any" is ever gone back to: what
// stands before it matched as early as it could.
func matches(w *watch, pattern, s []byte, r rules) (yes, ok bool) {
	p, i := 0, 0
	backP, backI := -1, 0
	for {
		if w.over(1) {
			return false, false
		}
		if p < len(pattern) {
			c, n := utf8.DecodeRune(pattern[p:])
			if c == r.many && c != r.escape {
				p += n
				backP, backI = p, i
				continue
			}
			if i < len(s) {
				if n, yes := r.step(w, pattern[p:], s[i:]); yes {
					_, size := utf8.DecodeRune(s[i:])
					p, i = p+n, i+size
					continue
				}
			}
		} else if i == len(s) {
			return true, true
		}
		if backP < 0 || backI >= len(s) {
			return false, true
		}
		_, size := utf8.DecodeRune(s[backI:])
		backI += size
		p, i = backP, backI
	}
}

// step matches one character of s with the start of pattern, and says how much of the pattern that was.
func (r rules) step(w *watch, pattern, s []byte) (int, bool) {
	have, _ := utf8.DecodeRune(s)
	c, n := utf8.DecodeRune(pattern)
	switch {
	case r.escape != 0 && c == r.escape:
		if n == len(pattern) {
			return 0, false
		}
		var m int
		c, m = utf8.DecodeRune(pattern[n:])
		n += m
	case c == r.one:
		return n, true
	case r.sets && c == '[':
		return r.set(w, pattern, have)
	}
	if r.fold {
		c, have = lower(c), lower(have)
	}
	return n, c == have
}

// set matches a character with a set like [abc], [a-z] or [^a-z]. A ] that stands first is one of its characters.
func (r rules) set(w *watch, pattern []byte, have rune) (int, bool) {
	at := 1
	next := func() (rune, bool) {
		if at >= len(pattern) {
			return 0, false
		}
		c, n := utf8.DecodeRune(pattern[at:])
		at += n
		w.left -= n
		return c, true
	}
	c, there := next()
	not := there && c == '^'
	if not {
		c, there = next()
	}
	found, before := false, rune(-1)
	if there && c == ']' {
		found = have == ']'
		c, there = next()
	}
	for there && c != ']' {
		if c == '-' && at < len(pattern) && pattern[at] != ']' && before >= 0 {
			c, _ = next()
			found = found || before <= have && have <= c
			before = -1
		} else {
			found = found || c == have
			before = c
		}
		c, there = next()
	}
	return at, there && found != not
}
