package domain

// What a statement of an sql step may be. It is a list of what is allowed: a statement
// of any other shape is refused. The authorizer of sqlbox holds the same line while it runs; this one also refuses what
// that one is not told of, a row that is replaced.

// token is a word, a sign or what stands in quotes, without them.
type token struct {
	text   string
	quoted bool
}

// space is what SQLite takes for one. Every other character from 0x80 on is part of a name to it, the no-break space
// included.
func space(c rune) bool { return c == ' ' || c >= '\t' && c <= '\r' }

func named(c rune) bool {
	return c >= 0x80 || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// scan splits a text of SQL as SQLite does, without its comments. plain says that outside what stands in quotes there is
// nothing but printable ASCII, spaces, tabs and line ends.
func scan(text string) (out []token, plain bool) {
	plain = true
	r := []rune(text)
	seen := func(from, to int) {
		for _, c := range r[from:to] {
			plain = plain && (c >= ' ' && c <= '~' || c == '\t' || c == '\n' || c == '\r')
		}
	}
	for i := 0; i < len(r); {
		from, c := i, r[i]
		switch {
		case space(c), c == 0xfeff: // a byte order mark is a space where a token would begin
			i++
		case c == '-' && i+1 < len(r) && r[i+1] == '-':
			for i < len(r) && r[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(r) && r[i+1] == '*':
			for i += 2; i < len(r) && (r[i] != '*' || i+1 >= len(r) || r[i+1] != '/'); i++ {
			}
			i = min(i+2, len(r))
		case c == '\'' || c == '"' || c == '`' || c == '[':
			end := c
			if c == '[' {
				end = ']'
			}
			var in []rune
			for i++; i < len(r); i++ {
				if r[i] == end {
					if end == ']' || i+1 >= len(r) || r[i+1] != end {
						i++
						break
					}
					i++
				}
				in = append(in, r[i])
			}
			out = append(out, token{string(in), true})
			continue
		case named(c):
			for i < len(r) && (named(r[i]) || r[i] == '$') {
				i++
			}
			out = append(out, token{text: string(r[from:i])})
		default:
			out = append(out, token{text: string(c)})
			i++
		}
		seen(from, i)
	}
	return out, plain
}

// capitals raises the letters of ASCII, which are the only ones that SQLite folds.
func capitals(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}

// Words gives the words and signs of a text of SQL, in capitals. Comments are left out, and what stands in quotes is
// one "?": so no name and no string is read as a word.
func Words(text string) []string {
	tokens, _ := scan(text)
	var out []string
	for _, t := range tokens {
		if t.quoted {
			out = append(out, "?")
		} else {
			out = append(out, capitals(t.text))
		}
	}
	return out
}

// CommandTarget gives the table of an insert that names the column called like its table, or nothing. In a full text
// table that is a command, "delete" and "delete-all" among them, which takes indexed text away.
func CommandTarget(text string) string {
	t, _ := scan(text)
	if len(t) == 0 || t[0].quoted || capitals(t[0].text) != "INSERT" {
		return ""
	}
	is := func(i int, word string) bool { return i < len(t) && !t[i].quoted && capitals(t[i].text) == word }
	i := 0
	for i < len(t) && !is(i, "INTO") {
		i++
	}
	i++
	if is(i+1, ".") {
		i += 2
	}
	if i >= len(t) {
		return ""
	}
	name := t[i].text
	table := capitals(t[i].text)
	i++
	if is(i, "AS") {
		i += 2
	}
	if !is(i, "(") {
		return ""
	}
	for i++; i < len(t) && !is(i, ")"); i++ {
		if capitals(t[i].text) == table {
			return name
		}
	}
	return ""
}

// odd gives the reason why a text of a template is refused for how it is written, or nothing.
func odd(text string) string {
	if _, plain := scan(text); !plain {
		return "character_not_allowed"
	}
	return ""
}

// Replaces says whether the words take the place of a row somewhere: that removes the row that was there. SQLite
// writes it three ways: REPLACE INTO, OR REPLACE and ON CONFLICT REPLACE, in triggers too.
func Replaces(words []string) bool {
	for i, w := range words {
		if w == "REPLACE" && (i > 0 && (words[i-1] == "OR" || words[i-1] == "CONFLICT") ||
			i+1 < len(words) && words[i+1] == "INTO") {
			return true
		}
	}
	return false
}

func starts(words []string, with ...string) bool {
	if len(words) < len(with) {
		return false
	}
	for i, w := range with {
		if words[i] != w {
			return false
		}
	}
	return true
}

// CheckStatement gives the reason why a statement is refused, or nothing. again says that running it a second time
// changes nothing by itself: it is a CREATE ... IF NOT EXISTS.
func CheckStatement(text string) (reason string, again bool) {
	if reason := odd(text); reason != "" {
		return reason, false
	}
	return statementKind(text)
}

// statementKind is CheckStatement without the rules for how a statement is written: what it does.
func statementKind(text string) (reason string, again bool) {
	w := Words(text)
	for len(w) > 0 && w[len(w)-1] == ";" {
		w = w[:len(w)-1]
	}
	switch {
	case len(w) == 0:
		return "empty_statement", false
	case Replaces(w):
		return "replaces_rows", false
	}
	for _, kind := range [][]string{{"CREATE", "TABLE"}, {"CREATE", "INDEX"}, {"CREATE", "UNIQUE", "INDEX"},
		{"CREATE", "VIEW"}, {"CREATE", "VIRTUAL", "TABLE"}} {
		if starts(w, kind...) {
			for _, x := range w {
				if x == ";" {
					return "more_than_one", false
				}
			}
			return "", starts(w[len(kind):], "IF", "NOT", "EXISTS")
		}
	}
	for _, x := range w {
		if x == ";" {
			return "more_than_one", false
		}
	}
	switch {
	case starts(w, "INSERT", "INTO"), starts(w, "INSERT", "OR", "IGNORE", "INTO"):
		return "", false
	case starts(w, "UPDATE") && (len(w) < 2 || w[1] != "OR" || starts(w, "UPDATE", "OR", "IGNORE")):
		return "", false
	case starts(w, "ALTER", "TABLE"):
		// ALTER TABLE name ADD, or schema.name ADD.
		if len(w) > 3 && (w[3] == "ADD" || len(w) > 5 && w[3] == "." && w[5] == "ADD") {
			return "", false
		}
	}
	return "statement_not_allowed", false
}
