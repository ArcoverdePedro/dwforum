package main

// Post formatting: a small markup turned into HTML here, on the server.
//
//	**bold**  *italic*  `code`  ||spoiler||  > quoted line  >>12 (a post)
//	``` on a line of its own opens and closes a block of code
//
// Everything that is not one of our own tags is escaped, and a link always
// shows its full address: its text cannot claim to lead somewhere else.

import (
	"html/template"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ref is where a ">>12" leads.
type ref struct {
	URL    string
	Author string
}

var refRe = regexp.MustCompile(`>>([0-9]{1,18})`)

// refIDs returns the posts s refers to, without repeats, at most limit.
func refIDs(s string, limit int) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, m := range refRe.FindAllStringSubmatch(s, -1) {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || seen[id] {
			continue
		}
		if len(out) == limit {
			break
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// formatText turns a post into HTML. A ">>12" not in refs stays plain text.
func formatText(s string, refs map[int64]ref) template.HTML {
	var b strings.Builder
	writeBlocks(&b, strings.Split(s, "\n"), refs, 0)
	return template.HTML(b.String()) // #nosec G203 -- writeBlocks and writeInline escape all of the user's text
}

func isFence(line string) bool { return strings.HasPrefix(line, "```") }

func isQuote(line string) bool {
	return strings.HasPrefix(line, ">") && (len(line) < 3 || line[1] != '>' || !isDigit(line[2]))
}

// writeBlocks writes lines, which the page shows with their line breaks
// (white-space: pre-wrap). Quotes nest up to 4 deep.
func writeBlocks(b *strings.Builder, lines []string, refs map[int64]ref, depth int) {
	text := false // the last thing written was a line of text
	for i := 0; i < len(lines); {
		switch {
		case isFence(lines[i]):
			end := i + 1
			for end < len(lines) && !isFence(lines[end]) {
				end++
			}
			b.WriteString("<pre>")
			// A newline right after <pre> is dropped by browsers; this one is ours.
			b.WriteString("\n" + template.HTMLEscapeString(strings.Join(lines[i+1:end], "\n")))
			b.WriteString("</pre>")
			i, text = end+1, false
		case isQuote(lines[i]) && depth < 4:
			var inner []string
			for ; i < len(lines) && isQuote(lines[i]); i++ {
				inner = append(inner, strings.TrimPrefix(lines[i][1:], " "))
			}
			b.WriteString("<blockquote>")
			writeBlocks(b, inner, refs, depth+1)
			b.WriteString("</blockquote>")
			text = false
		default:
			if text {
				b.WriteByte('\n')
			}
			writeInline(b, lines[i], refs)
			i, text = i+1, true
		}
	}
}

// marks are the delimiters that wrap other formatting. "**" before "*".
var marks = []struct{ delim, open, end string }{
	{"**", "<strong>", "</strong>"},
	{"||", `<span class="spoiler" tabindex="0">`, "</span>"},
	{"*", "<em>", "</em>"},
}

// writeInline writes one line. Each delimiter closes at its next occurrence,
// so what is inside never has it again: the recursion is at most one level
// per delimiter, and the time stays linear in the length.
func writeInline(b *strings.Builder, s string, refs map[int64]ref) {
	start := 0 // text from here on is not written yet
	flush := func(end int) { b.WriteString(template.HTMLEscapeString(s[start:end])) }
	missing := map[string]bool{} // no further occurrence on this line
	// span finds the text between the delimiter at i and the next one.
	span := func(i int, delim string) (inner string, ok bool) {
		if missing[delim] {
			return "", false
		}
		rest := s[i+len(delim):]
		n := strings.Index(rest, delim)
		if n < 0 {
			missing[delim] = true
		}
		if n <= 0 {
			return "", false
		}
		return rest[:n], true
	}
next:
	for i := 0; i < len(s); {
		switch s[i] {
		case '`':
			if inner, ok := span(i, "`"); ok {
				flush(i)
				b.WriteString("<code>" + template.HTMLEscapeString(inner) + "</code>")
				i += len(inner) + 2
				start = i
				continue
			}
		case '*', '|':
			for _, m := range marks {
				if !strings.HasPrefix(s[i:], m.delim) {
					continue
				}
				inner, ok := span(i, m.delim)
				end := i + len(inner) + 2*len(m.delim)
				if ok && (m.delim != "*" || isEmphasis(s, i, end)) {
					flush(i)
					b.WriteString(m.open)
					writeInline(b, inner, refs)
					b.WriteString(m.end)
					i, start = end, end
				} else {
					i += len(m.delim)
				}
				continue next
			}
		case '>':
			if loc := refRe.FindStringSubmatchIndex(s[i:min(len(s), i+20)]); loc != nil && loc[0] == 0 {
				id, _ := strconv.ParseInt(s[i+2:i+loc[1]], 10, 64) // digits only, and few enough
				if r, ok := refs[id]; ok {
					flush(i)
					b.WriteString(`<a href="` + template.HTMLEscapeString(r.URL) + `">&gt;&gt;` +
						strconv.FormatInt(id, 10) + " (" + template.HTMLEscapeString(r.Author) + ")</a>")
					start = i + loc[1]
				}
				i += loc[1]
				continue
			}
		case 'h':
			u, n := linkAt(s[i:])
			if u != "" {
				flush(i)
				e := template.HTMLEscapeString(u)
				b.WriteString(`<a href="` + e + `" rel="nofollow noopener noreferrer">` + e + "</a>")
				i += len(u)
				start = i
				continue
			}
			if n > 0 { // malformed: reading its inside again and again takes quadratic time
				i += n
				continue
			}
		}
		i++
	}
	flush(len(s))
}

// isEmphasis: the *...* at s[i:end] wraps words, unlike the ones in 2*3*4.
func isEmphasis(s string, i, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:i])
	after, _ := utf8.DecodeRuneInString(s[end:])
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	return !word(before) && !word(after) && s[i+1] != ' ' && s[end-2] != ' '
}

// linkAt returns the http(s) address s starts with, or "", and how much of s
// it read to tell.
func linkAt(s string) (link string, read int) {
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return "", 0
	}
	if n := strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsGraphic(r) || strings.ContainsRune("<>\"`|", r)
	}); n >= 0 {
		s = s[:n]
	}
	read = len(s)
	// Punctuation that belongs to the sentence, not to the address.
	s = strings.TrimRight(s, ".,;:!?'*")
	if strings.HasSuffix(s, ")") && !strings.Contains(s, "(") {
		s = strings.TrimRight(s, ").,;:!?'*")
	}
	if u, err := url.Parse(s); err != nil || u.Host == "" {
		return "", read
	}
	return s, read
}

var spoilerRe = regexp.MustCompile(`\|\|[^\n]+?\|\|`)

// hideSpoilers is for places that show a post's raw text.
func hideSpoilers(s string) string { return spoilerRe.ReplaceAllString(s, "[spoiler]") }

const excerptLen = 240

// excerpt is a short piece of a post for lists: around the first of words
// found in it, or its beginning.
func excerpt(body string, words []string) string {
	text := []rune(strings.Join(strings.Fields(hideSpoilers(body)), " "))
	from := 0
	if len(text) > excerptLen && len(words) > 0 {
		lower := strings.Map(unicode.ToLower, string(text))
		for _, w := range words {
			if n := strings.Index(lower, strings.Map(unicode.ToLower, w)); n >= 0 {
				from = max(0, utf8.RuneCountInString(lower[:n])-60)
				break
			}
		}
	}
	to := min(len(text), from+excerptLen)
	out := string(text[from:to])
	if from > 0 {
		out = "…" + out
	}
	if to < len(text) {
		out += "…"
	}
	return out
}

// quoteText is what a reply that quotes a post starts with: a link to it and
// its text, without what it was itself quoting.
func quoteText(id int64, body string) string {
	var b strings.Builder
	b.WriteString(">>" + strconv.FormatInt(id, 10) + "\n")
	left := 500
	for line := range strings.SplitSeq(hideSpoilers(body), "\n") {
		if isQuote(line) || strings.TrimSpace(line) == "" {
			continue
		}
		r := []rune(line)
		if len(r) > left {
			b.WriteString("> " + string(r[:left]) + "…\n")
			break
		}
		left -= len(r)
		b.WriteString("> " + line + "\n")
	}
	return b.String() + "\n"
}
