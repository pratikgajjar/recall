// Package mask hides credentials in text someone else will read: a search
// snippet, a transcript, a stored message.
//
// It masks what has the shape of a credential: a vendor's token prefix, a
// private key block, an Authorization value, a URL's password or signature,
// a value that looks random under a name such as password or api_key, and
// base64 or percent-encoded text that decodes to one of these. A token
// broken by a line wrap, a string concatenation, an invisible character, a
// colour code or a search mark is
// still one token. Hashes, ids, paths, code references and images stay.
//
// Not masked: a password that is a plain word, and a random string with
// nothing around it that says what it is.
package mask

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// span is the bytes [from, to) of a text that hold a credential.
type span struct{ from, to int }

// Text returns s with each credential replaced by with.
func Text(s, with string) string { return replace(s, spans(s), with) }

func replace(s string, found []span, with string) string {
	if len(found) == 0 {
		return s
	}
	var b strings.Builder
	at := 0
	for _, f := range found {
		b.WriteString(s[at:f.from])
		b.WriteString(with)
		at = f.to
	}
	b.WriteString(s[at:])
	return b.String()
}

// Value is Text for a value stored under a name: a JSON field, a header.
func Value(name, value, with string) string {
	kind := secretName(name)
	switch {
	case kind == notSecret:
		return Text(value, with)
	case isCookie(name):
		return replace(value, merge(append(spans(value), cookies(value)...)), with)
	case namedValue(name, value) == len(value) || whole(kind, value):
		return with
	}
	return Text(value, with)
}

// JSON returns raw, one or more JSON documents, with each credential inside
// a string replaced by with. A field's name counts. Every other byte stays
// as it is.
func JSON(raw []byte, with string) []byte {
	var out []byte
	at, name := 0, ""
	// in holds the open brackets: an array's elements all go by its name, and
	// {"name": "DB_PASSWORD", "value": …} names one field in another.
	type bracket struct {
		array       bool
		name, label string
	}
	in := []bracket{{}}
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			switch top := &in[len(in)-1]; raw[i] {
			case '{', '[':
				in = append(in, bracket{array: raw[i] == '[', name: name})
				if raw[i] == '{' {
					name = ""
				}
			case '}', ']':
				if len(in) > 1 {
					in = in[:len(in)-1]
				}
				name = ""
			case ',':
				name = ""
				if top.array {
					name = top.name
				}
			}
			i++
			continue
		}
		end := i + 1
		for end < len(raw) && raw[end] != '"' {
			if raw[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(raw) { // cut off inside a string
			if s := string(raw[i+1:]); Value(name, s, with) != s {
				return append(append(append(out, raw[at:i+1]...), Value(name, s, with)...), '"')
			}
			break
		}
		end++
		lit := raw[i:end]
		next := end
		for next < len(raw) && (raw[next] == ' ' || raw[next] == '\t' || raw[next] == '\n' || raw[next] == '\r') {
			next++
		}
		isKey := next < len(raw) && raw[next] == ':'
		var s string
		if json.Unmarshal(lit, &s) != nil {
			s = string(lit[1 : len(lit)-1]) // not quite JSON: as it stands
		}
		top := &in[len(in)-1]
		if len(lit) >= minSecret {
			masked := ""
			switch {
			case isKey:
				masked = Text(s, with)
			case top.label != "" && strings.EqualFold(name, "value"):
				masked = Value(top.label, s, with)
			default:
				masked = Value(name, s, with)
			}
			if masked != s {
				enc, _ := json.Marshal(masked)
				out = append(append(out, raw[at:i]...), enc...)
				at = end
			}
		}
		if isKey {
			name = s
		} else if strings.EqualFold(name, "name") || strings.EqualFold(name, "key") {
			top.label = s
		}
		i = end
	}
	if at == 0 {
		return raw
	}
	return append(out, raw[at:]...)
}

// Snippet masks a piece cut out of full, with a search's marks (« and »
// around a match, … at a cut) in it: what it shows of a credential is
// masked even when its own text no longer says so. cutStart says full itself
// starts in the middle of a longer text.
func Snippet(snippet, full, with string, cutStart bool) string {
	found := spans(full)
	if cutStart {
		found = merge(append(found, headSpans(full)...))
	}
	if len(found) == 0 {
		return Text(snippet, with)
	}
	unmark := strings.NewReplacer("«", "", "»", "")
	plain := unmark.Replace(strings.TrimSuffix(strings.TrimPrefix(snippet, "…"), "…"))
	from := -1
	if plain != "" && !strings.ContainsAny(full, "«»") {
		// The same words may stand in two places: take one that holds a
		// credential, if any does.
		for at := 0; ; at++ {
			i := strings.Index(full[at:], plain)
			if i < 0 {
				break
			}
			at += i
			hit := slices.ContainsFunc(found, func(f span) bool { return f.from < at+len(plain) && f.to > at })
			if from < 0 || hit {
				from = at
			}
			if hit {
				break
			}
		}
	}
	if from < 0 {
		// Not in full as it is: hide each word that is in a credential there.
		out := words.ReplaceAllStringFunc(unmark.Replace(snippet), func(w string) string {
			if slices.ContainsFunc(found, func(f span) bool { return strings.Contains(full[f.from:f.to], w) }) {
				return with
			}
			return w
		})
		return Text(out, with)
	}
	var b strings.Builder
	at, hidden := from, -1
	rest := snippet
	if cut, ok := strings.CutPrefix(rest, "…"); ok {
		b.WriteString("…")
		rest = cut
	}
	rest, tail := strings.CutSuffix(rest, "…")
	for i := 0; i < len(rest); {
		_, size := utf8.DecodeRuneInString(rest[i:])
		piece := rest[i : i+size]
		i += size
		in := slices.IndexFunc(found, func(f span) bool { return at >= f.from && at < f.to })
		if piece == "«" || piece == "»" {
			b.WriteString(piece)
			continue
		}
		at += size
		if in < 0 {
			b.WriteString(piece)
		} else if hidden != in {
			b.WriteString(with)
			hidden = in
		}
	}
	if tail {
		b.WriteString("…")
	}
	return b.String()
}

// headSpans finds what a cut left at the start of s: the end of a word that
// may be a token's, and of a private key's body.
func headSpans(s string) []span {
	var out []span
	if n := strings.IndexAny(s, " \t\r\n"); n != 0 {
		if n < 0 {
			n = len(s)
		}
		if n >= 6 && (random(s[:n]) || n < 16 && strings.ContainsAny(s[:n], "0123456789")) {
			out = append(out, span{0, n})
		}
	}
	if m := pemEnd.FindStringIndex(s); m != nil && !strings.Contains(s[:m[0]], "-----BEGIN") {
		out = append(out, span{0, m[0]})
	} else if m := pemBody.FindStringIndex(s); m != nil {
		out = append(out, span{m[0], m[1]})
	}
	return out
}

const (
	// minSecret is the shortest value taken for a credential.
	minSecret = 8
	// maxNamed is how much of a named value is read to judge it.
	maxNamed = 256
	// brk is what can break a token in two without ending it: a line wrap
	// with its indent, or a string concatenation.
	brk = "(?:\\\\?\\r?\\n[ \\t]*|[\"'`][ \\t]*(?:\\+|\\\\)?[ \\t]*\\r?\\n?[ \\t]*\\+?[ \\t]*[\"'`])"
)

// shape is a credential known by its own form: re, read from where one of
// starts begins. word says it must not begin inside a word (task-… holds
// sk-…). A group is the part that is secret, else it is the whole match.
type shape struct {
	starts []string
	word   bool
	re     *regexp.Regexp
}

// fixed is a token of n characters after its prefix, however it is broken.
func fixed(prefix, class, n string) string {
	return prefix + `(?:` + brk + `?` + class + `){` + n + `}`
}

func form(word bool, re string, starts ...string) shape {
	return shape{starts, word, regexp.MustCompile(`^(?:` + re + `)`)}
}

var shapes = []shape{
	// GitHub: whole though broken in two, or of any length, such as a cut one.
	form(false, fixed(`gh[pousr]_`, `[A-Za-z0-9]`, `36`)+`|gh[pousr]_[A-Za-z0-9]{10,}(?:[._-][\w-]{10,})*`, "ghp_", "gho_", "ghu_", "ghs_", "ghr_"),
	form(false, fixed(`github_pat_`, `\w`, `82`)+`|github_pat_\w{10,}`, "github_pat_"),
	// Slack: tokens, app tokens, and a webhook, whose path is its secret.
	// One of no fixed length goes on after a break only while short of whole:
	// the next line is another variable's more often.
	form(false, `(?:xox[a-z]|xapp)-(?:\d[\w-]{0,44}`+brk+`[\w-]{8,}|\d[\w-]{7,}|[\w%+/-]{24,})`, "xox", "xapp-"),
	form(false, `hooks\.slack\.com/(?:services|workflows|triggers)/([^\s"'<>()|\x60\\]+)`, "hooks.slack.com/"),
	// AWS key id; strong looks for the secret near it.
	form(true, fixed(`A[KS]IA`, `[0-9A-Z]`, `16`)+`\b`, "AKIA", "ASIA"),
	// Google: API key, OAuth token and client secret.
	form(false, fixed(`AIza`, `[\w-]`, `35`)+`|AIza[\w-]{16,}`, "AIza"),
	form(false, `ya29\.[\w.-]{16,}`, "ya29."),
	form(false, `GOCSPX-[\w-]{16,}`, "GOCSPX-"),
	// Anthropic, OpenAI and those who copied their form.
	form(true, `sk-(?:ant|proj|svcacct|admin|or|lf)-(?:[\w-]{0,90}`+brk+`[\w-]{12,}|[\w-]{12,})|sk-[A-Za-z0-9]{20,}`, "sk-"),
	// Stripe.
	form(false, `[sr]k_(?:live|test)_\w{8,}`, "sk_live_", "sk_test_", "rk_live_", "rk_test_"),
	form(false, `whsec_[\w+/=]{16,}`, "whsec_"),
	// Others with a prefix of their own.
	form(false, `lin_(?:api|oauth)_\w{16,}`, "lin_api_", "lin_oauth_"),
	form(false, `npm_[A-Za-z0-9]{30,}`, "npm_"),
	form(false, `glpat-[\w-]{16,}`, "glpat-"),
	form(true, `hf_[A-Za-z0-9]{30,}`, "hf_"),
	form(true, `gsk_[A-Za-z0-9]{20,}`, "gsk_"),
	form(true, `xai-[A-Za-z0-9]{20,}`, "xai-"),
	form(true, `SG\.[\w-]{16,}\.[\w-]{16,}`, "SG."),
	form(true, `ntn_[A-Za-z0-9]{20,}`, "ntn_"),
	form(false, `pypi-[\w-]{40,}`, "pypi-"),
	form(false, `dop_v1_[0-9a-f]{32,}`, "dop_v1_"),
	form(false, `tskey-[a-z]+-[\w-]{12,}`, "tskey-"),
	form(false, `shp(?:at|ss)_[0-9a-fA-F]{24,}`, "shpat_", "shpss_"),
	form(false, `sntry[su]_[\w+/=]{24,}`, "sntrys_", "sntryu_"),
	form(false, `:(AA[\w-]{33})\b`, ":AA"), // Telegram bot
	form(false, `discord(?:app)?\.com/api/webhooks/\d+/([\w-]{20,})`, "discord.com/api/webhooks/", "discordapp.com/api/webhooks/"),
	form(true, `sshpass[ \t]+-p[ \t]*["']?([^\s"'$<{]{4,})`, "sshpass"),
	form(true, `eyJ[\w-]{8,}\.eyJ[\w-]{8,}(?:\.[\w-]*)?`, "eyJ"),
}

// window is how far a pattern reads from where it starts. A longer token
// goes on for as long as its characters do.
const window = 2048

// at matches re at the start of s, and returns what its group, or all of
// it, holds.
func at(re *regexp.Regexp, s string) (span, bool) {
	m := re.FindStringSubmatchIndex(s[:min(len(s), window)])
	if m == nil {
		return span{}, false
	}
	f := span{m[0], m[1]}
	if len(m) > 2 && m[2] >= 0 {
		f = span{m[2], m[3]}
	}
	if m[1] == window {
		for f.to < len(s) && tokenByte(s[f.to]) {
			f.to++
		}
	}
	return f, true
}

func tokenByte(c byte) bool { return isWord(rune(c)) || strings.IndexByte("_-.+/=%", c) >= 0 }

// edge says a word can start at i: also after an escape (\n) or a percent code.
func edge(s string, i int) bool {
	if i == 0 || !isWord(rune(s[i-1])) && s[i-1] != '_' {
		return true
	}
	return i > 1 && s[i-2] == '\\' || i > 2 && s[i-3] == '%' || i > 5 && s[i-6:i-4] == `\u`
}

var (
	awsSecret = regexp.MustCompile(`[A-Za-z0-9/+]{40,}`)
	pemWhole  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(.*?)-----END [A-Z0-9 ]*PRIVATE KEY`)
	pemOpen   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----((?:(?:\s|\\[nr])*[A-Za-z0-9+/=]{4,})+)`)
	pemEnd    = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY`)
	pemBody   = regexp.MustCompile(`(?:[A-Za-z0-9+/]{60,76}\r?\n){3,}[A-Za-z0-9+/=]*`)
	// userinfo is a URL's user and password. The password may hold a bare #
	// or ?, which a port does not: http://host:3000?email=a@b has none.
	userinfo = regexp.MustCompile(`^://([^\s/:@"'<>|]*):([^\s/@"'<>|]+)@[^\s@]`)
	scheme   = regexp.MustCompile(`^(?i:asic|earer)(?:\s|\\?["'\x60]|\+|%20|:)+([\w.~+/%=-]+(?:\r?\n[ \t]*[A-Za-z0-9+/=]+)*)`)
	curlUser = regexp.MustCompile(`^(?:-u|-user)[ =]*["']?[^\s:"']+:([^\s"']+)`)
	flag     = regexp.MustCompile(`^--([A-Za-z][\w-]*)[ \t]+["']?([^\s"']+)`)
	words    = regexp.MustCompile(`\w{6,}`)
	port     = regexp.MustCompile(`^\d{1,5}(?:[?#]|$)`)
	bareUser = regexp.MustCompile(`^://([A-Za-z0-9_]{16,}):?@[^\s@]`)
	field    = regexp.MustCompile(`(?i)\\?["'](?:name|key)\\?["']\s*[:=]\s*\\?["']([\w.-]{2,100})\\?["']\s*,\s*\\?["']value\\?["']\s*[:=]\s*\\?["']([^"'\\\s]{6,512})`)
	element  = regexp.MustCompile(`<([\w:.-]{2,100})>([^<>\s]{6,512})</`)
	// hidden is what shows nothing, or a colour, or a search's mark around a
	// match, and can stand inside a token: format characters, a terminal's
	// escape sequences, also written out, and « ».
	hidden = regexp.MustCompile("(?:[" + formats + "«»]|(?:\x1b|\\\\(?:u001[bB]|x1[bB]|0?33|e))\\[[0-9;?]*[A-Za-z])+")
)

const formats = "\u00ad\u034f\u061c\u180e\u200b-\u200f\u2060-\u2064\ufe0f\ufeff"

func isWord(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
}

// spans finds every credential in s, in order, none overlapping.
func spans(s string) []span {
	if len(s) < minSecret {
		return nil
	}
	plain := merge(append(strong(s, 0), named(s)...))
	marks := hidden.FindAllStringIndex(s, -1)
	if len(marks) == 0 {
		return plain
	}
	// One inside a token hides it, and so does one that ends in a letter in
	// front of it. Look without them, mapping back, and with a space for each.
	spaced := []byte(s)
	for _, m := range marks {
		copy(spaced[m[0]:m[1]], strings.Repeat(" ", m[1]-m[0]))
	}
	out := append(plain, append(strong(string(spaced), 0), named(string(spaced))...)...)
	var b strings.Builder
	var starts, shift []int // from b's offset starts[i] on, s's is shift[i] more
	at := 0
	for _, m := range marks {
		b.WriteString(s[at:m[0]])
		starts, shift = append(starts, b.Len()), append(shift, m[1]-b.Len())
		at = m[1]
	}
	b.WriteString(s[at:])
	back := func(i int) int {
		n, found := slices.BinarySearch(starts, i)
		if found {
			n++
		}
		if n == 0 {
			return i
		}
		return i + shift[n-1]
	}
	for _, f := range append(strong(b.String(), 0), named(b.String())...) {
		out = append(out, span{back(f.from), back(f.to-1) + 1})
	}
	return merge(out)
}

func merge(in []span) []span {
	slices.SortFunc(in, func(a, b span) int { return cmp.Or(a.from-b.from, a.to-b.to) })
	var out []span
	for _, f := range in {
		if f.to <= f.from {
			continue
		}
		if n := len(out); n > 0 && f.from < out[n-1].to {
			out[n-1].to = max(out[n-1].to, f.to)
			continue
		}
		out = append(out, f)
	}
	return out
}

// each calls fn with every place lit stands in s, up to where fn returns.
func each(s, lit string, fn func(i int) (next int)) {
	for i := 0; i < len(s); {
		n := strings.Index(s[i:], lit)
		if n < 0 {
			return
		}
		i += n
		i = max(fn(i), i+1)
	}
}

// strong finds credentials that need no name: shapes, keys, URLs, and
// encoded text that decodes to one, depth encodings deep.
func strong(s string, depth int) []span {
	var out []span
	add := func(from, to int) int {
		out = append(out, span{from, to})
		return to
	}
	for _, sh := range shapes {
		for _, lit := range sh.starts {
			each(s, lit, func(i int) int {
				if sh.word && !edge(s, i) {
					return 0
				}
				f, ok := at(sh.re, s[i:])
				if !ok && lit == "eyJ" { // a header longer than the window
					run := i
					for run < len(s) && (tokenByte(s[run]) && s[run] != '/') {
						run++
					}
					if run-i > window {
						if strings.Contains(s[i:run], ".eyJ") {
							return add(i, run)
						}
						return run
					}
				}
				if !ok {
					return 0
				}
				if lit == "AKIA" || lit == "ASIA" {
					// The secret follows its id: in a CSV, a note, a config.
					near := s[i+f.to : min(len(s), i+f.to+200)]
					for _, m := range awsSecret.FindAllStringIndex(near, -1) {
						if m[1]-m[0] == 40 && mixed(near[m[0]:m[1]]) {
							add(i+f.to+m[0], i+f.to+m[1])
						}
					}
				}
				return add(i+f.from, i+f.to)
			})
		}
	}
	if strings.Contains(s, "PRIVATE KEY") {
		for _, re := range []*regexp.Regexp{pemWhole, pemOpen} {
			for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
				if len(strings.TrimSpace(s[m[2]:m[3]])) >= 16 {
					add(m[2], m[3])
				}
			}
		}
	}
	each(s, "://", func(i int) int {
		m := userinfo.FindStringSubmatchIndex(s[i:min(len(s), i+window)])
		if m == nil {
			if m := bareUser.FindStringSubmatchIndex(s[i:min(len(s), i+window)]); m != nil && (random(s[i+m[2] : i+m[3]])) {
				return add(i+m[2], i+m[3])
			}
			return 0
		}
		user, pass := s[i+m[2]:i+m[3]], s[i+m[4]:i+m[5]]
		if pass == "x-oauth-basic" && random(user) {
			return add(i+m[2], i+m[3])
		}
		if len(pass) >= 3 && pass != user && !port.MatchString(pass) && !placeholder(pass) {
			add(i+m[4], i+m[5])
		}
		return i + m[5]
	})
	each(s, "=", func(i int) int { // a URL's parameter
		from := i
		for from > 0 && i-from < 64 && (isWord(rune(s[from-1])) || strings.IndexByte("_.%-", s[from-1]) >= 0) {
			from--
		}
		if from == i || from == 0 || strings.IndexByte("?&;#", s[from-1]) < 0 {
			return 0
		}
		name, v := s[from:i], until(s[i+1:], " \t\r\n&\"'<>|\\`)")
		if strings.EqualFold(name, "x-amz-signature") && v != "" || paramSecret(name) && random(v) && !reference(v) && !(uuid.MatchString(v) && secretName(name) == notSecret) {
			return add(i+1, i+1+len(v))
		}
		return 0
	})
	for _, name := range []string{"asic", "ASIC", "earer", "EARER"} {
		each(s, name, func(i int) int {
			if i == 0 || strings.IndexByte("bB", s[i-1]) < 0 || !edge(s, i-1) {
				return 0
			}
			m := scheme.FindStringSubmatchIndex(s[i:min(len(s), i+2*window)])
			if m == nil {
				return 0
			}
			from := i + m[2]
			v := s[from : i+m[3]]
			if len(name) == 4 {
				if v, to := wrapped(v, from); basicPair(v) {
					return add(from, to)
				}
				return 0
			}
			if v = strings.TrimRight(until(v, "\r\n"), "."); random(v) && !reference(v) {
				return add(from, from+len(v))
			}
			return 0
		})
	}
	for _, name := range []string{" -u", "-user"} {
		each(s, name, func(i int) int {
			i += strings.IndexByte(name, '-')
			if f, ok := at(curlUser, s[i:]); ok && random(s[i+f.from:i+f.to]) && !reference(s[i+f.from:i+f.to]) && !numericUser.MatchString(s[i:i+f.from]) {
				return add(i+f.from, i+f.to)
			}
			return 0
		})
	}
	if depth >= 2 {
		return out
	}
	for i := 0; i < len(s); i++ { // base64
		if !base64Byte(s[i]) {
			continue
		}
		from := i
		for i < len(s) && base64Byte(s[i]) {
			i++
		}
		if i-from < 16 {
			continue
		}
		if i-from >= 60 && (decodes(s[from:i])) { // a tool may have wrapped it
			for i < len(s) {
				rest := strings.TrimLeft(s[i:], " \t\r\n")
				gap := s[i : len(s)-len(rest)]
				n := 0
				for n < len(rest) && base64Byte(rest[n]) {
					n++
				}
				if n == 0 || strings.Count(gap, "\n") != 1 {
					break
				}
				i += len(gap) + n
				if n < 60 {
					break
				}
			}
		}
		for i < len(s) && s[i] == '=' {
			i++
		}
		v, to := wrapped(s[from:i], from)
		if t := decoded(v); t != "" && len(strong(t, depth+1)) > 0 {
			add(from, to)
		} else { // after a path or a URL: base64 has a / of its own
			for tail, n := from, 0; n < 8; n++ {
				j := strings.IndexByte(s[tail:i], '/')
				if tail += j + 1; j < 0 || i-tail < 16 {
					break
				}
				if t := decoded(s[tail:i]); t != "" && len(strong(t, depth+1)) > 0 {
					add(tail, i)
					break
				}
			}
		}
		i-- // what ended it may be the = after a name
	}
	each(s, "%", func(i int) int { // percent codes: the word around one
		from, to := i, i
		for from > 0 && i-from < window && tokenByte(s[from-1]) {
			from--
		}
		for to < len(s) && tokenByte(s[to]) {
			to++
		}
		raw := s[from:to]
		if t, err := url.PathUnescape(raw); err == nil && t != raw && len(strong(raw, 2)) == 0 && len(strong(t, depth+1)) > 0 {
			add(from, to)
		}
		return to
	})
	return out
}

func base64Byte(c byte) bool { return isWord(rune(c)) || strings.IndexByte("+/_-", c) >= 0 }

func until(s, ends string) string {
	if i := strings.IndexAny(s, ends); i >= 0 {
		return s[:i]
	}
	return s
}

// wrapped joins base64 that a tool wrapped: each line but the last is full,
// 60 characters or more. It returns the joined text and where it ends, given
// where it starts.
func wrapped(v string, from int) (string, int) {
	lines := strings.SplitAfter(v, "\n")
	joined, to := "", from
	for i, l := range lines {
		text := strings.TrimSpace(l)
		if i > 0 && len(strings.TrimSpace(lines[i-1])) < 60 {
			break
		}
		joined += text
		to = from + strings.Index(v[to-from:], text) + (to - from) + len(text)
	}
	return joined, to
}

// decoded is the text base64 v stands for, or "" when it is not text: an
// image, a hash, a path.
func decoded(v string) string {
	v = strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(v, "="))
	if len(v)%4 == 1 {
		v = v[:len(v)-1]
	}
	if !decodes(v) {
		return ""
	}
	b, err := base64.RawStdEncoding.DecodeString(v)
	if err != nil || !printable(b[:max(len(b)-3, 0)]) { // a cut may end inside a character
		return ""
	}
	return string(b)
}

// decodes says v's first bytes are text.
func decodes(v string) bool {
	v = strings.NewReplacer("-", "+", "_", "/").Replace(v[:min(len(v), 64)&^3])
	head, err := base64.RawStdEncoding.DecodeString(v)
	return err == nil && printable(head)
}

func printable(b []byte) bool {
	for _, c := range b {
		if c < ' ' && c != '\n' && c != '\r' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return len(b) > 0 && (utf8.Valid(b) || utf8.Valid(b[:max(len(b)-3, 0)]))
}

// basicPair says v is Basic's base64 of user:password.
func basicPair(v string) bool {
	if t, err := url.PathUnescape(v); err == nil {
		v = t
	}
	if len(strings.TrimRight(v, "=")) < minSecret {
		return false
	}
	user, pass, ok := strings.Cut(decoded(v), ":")
	return ok && user+pass != "" && !placeholder(pass)
}

// named finds values that look like a credential under a name that says so.
func named(s string) []span {
	var out []span
	const marks = "\\\"'`*_" // quotes, escaped or not, and Slack's bold and code
	done := 0                // where the last credential ended: a name inside it is not one
	for i := 0; i < len(s); i++ {
		if s[i] != ':' && s[i] != '=' {
			continue
		}
		// The name before it.
		to := len(strings.TrimRight(s[max(done, i-16):i], " \t")) + max(done, i-16)
		to = len(strings.TrimRight(s[max(done, to-8):to], marks)) + max(done, to-8)
		from := to
		for from > done && to-from <= 100 && (isWord(rune(s[from-1])) || strings.IndexByte("_.-", s[from-1]) >= 0) {
			from--
		}
		if from == to || secretName(s[from:to]) == notSecret {
			continue
		}
		name := s[from:to]
		if name == "PASS" && s[i] == ':' { // go test's --- PASS: TestX2
			continue
		}
		at := i + 1
		if at < len(s) && (s[i] == ':' && s[at] == '=' || s[i] == '=' && s[at] == '>') {
			at++
		}
		begin := at
		at = len(s) - len(strings.TrimLeft(s[at:], marks+" \t"))
		if isCookie(name) {
			if pairs := cookies(until(s[at:min(len(s), at+4*window)], "\r\n\"'`")); len(pairs) > 0 {
				for _, p := range pairs {
					out = append(out, span{at + p.from, at + p.to})
					done = at + p.to
				}
				i = done - 1
				continue
			}
		}
		if from, v := quoted(s, begin); v != "" && whole(secretName(name), v) {
			out, done = append(out, span{from, from + len(v)}), from+len(v)
			i = done - 1
			continue
		}
		if from, v := nextLine(s, at); v != "" && generated(v) && !reference(v) {
			out, done = append(out, span{from, from + len(v)}), from+len(v)
			i = done - 1
			continue
		}
		n := namedValue(name, s[at:])
		if n == 0 {
			continue
		}
		done = at + n
		if m := authScheme.FindStringIndex(s[at:min(len(s), at+16)]); m != nil {
			at += m[1]
		}
		out = append(out, span{at, done})
		i = done - 1
	}
	each(s, "--", func(i int) int {
		m := flag.FindStringSubmatchIndex(s[i:min(len(s), i+window)])
		if m == nil {
			return 0
		}
		if v := s[i+m[4] : i+m[5]]; namedValue(s[i+m[2]:i+m[3]], v) == len(v) {
			out = append(out, span{i + m[4], i + m[5]})
		}
		return i + m[3]
	})
	for _, re := range []*regexp.Regexp{field, element} {
		if re == field && !strings.Contains(s, "alue") && !strings.Contains(s, "ALUE") || re == element && !strings.Contains(s, "</") {
			continue
		}
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			if name, v := s[m[2]:m[3]], s[m[4]:m[5]]; namedValue(name, v) == len(v) || whole(secretName(name), v) {
				out = append(out, span{m[4], m[5]})
			}
		}
	}
	return out
}

// quoted is the value that opens with a quote at s[at:], up to the same
// quote on its line, and where it starts.
func quoted(s string, at int) (int, string) {
	for at < len(s) && (s[at] == ' ' || s[at] == '\t' || s[at] == '*' || s[at] == '_') {
		at++
	}
	q := at
	for q < len(s) && s[q] == '\\' {
		q++
	}
	if q >= len(s) || strings.IndexByte("\"'`", s[q]) < 0 {
		return 0, ""
	}
	shut := s[at : q+1]
	v := until(s[q+1:min(len(s), q+1+maxNamed)], "\r\n")
	n := strings.Index(v, shut)
	if n < 0 {
		return 0, ""
	}
	return q + 1, v[:n]
}

// nextLine is the value alone on the line after s[at:], when nothing is left
// on this one, and where it starts.
func nextLine(s string, at int) (int, string) {
	rest := strings.TrimPrefix(s[at:min(len(s), at+maxNamed)], "\r")
	if !strings.HasPrefix(rest, "\n") {
		return 0, ""
	}
	line := until(rest[1:], "\r\n")
	v := strings.Trim(line, " \t\"'`*")
	if v == "" || strings.ContainsAny(v, " \t:=") {
		return 0, ""
	}
	return len(s) - len(s[at:]) + strings.Index(s[at:], v), v
}

func isCookie(name string) bool {
	return len(name) >= 6 && strings.EqualFold(name[len(name)-6:], "cookie")
}

// cookies finds the values in k=v; k2=v2.
func cookies(s string) []span {
	var out []span
	each(s, "=", func(i int) int {
		v := until(s[i+1:], "; \t\r\n,\"'")
		name := strings.ToLower(s[strings.LastIndexAny(s[:i], "; \t")+1 : i])
		if name == "" || name == "expires" || name == "path" || name == "domain" || !random(v) || reference(v) {
			return i + 1
		}
		out = append(out, span{i + 1, i + 1 + len(v)})
		return i + 1 + len(v)
	})
	return out
}

// whole says v, all of it the value of a name of this kind, is a credential:
// punctuation in it ends nothing.
func whole(kind nameKind, v string) bool {
	switch {
	case kind == notSecret || len(v) < 6 || placeholder(v) || reference(v) || uuid.MatchString(v):
		return false
	case generated(v):
		return true
	case strings.ContainsAny(v, " \t\r\n,=:/(){}[]<>"): // words, a list, a spec, code
		return false
	}
	return random(v) || kind == password && strings.ContainsAny(v, "0123456789!@#%^&")
}

// generated says v's letters and digits look drawn at random: ten or more, of
// all three classes, changing class more often than a name or words do.
func generated(v string) bool {
	n, turns, seen, last := 0, 0, 0, 0
	for i := range len(v) {
		class := 0
		switch c := v[i]; {
		case c >= '0' && c <= '9':
			class = 1
		case c >= 'A' && c <= 'Z':
			class = 2
		case c >= 'a' && c <= 'z':
			class = 4
		default:
			continue
		}
		if last != 0 && class != last && !(last == 2 && class == 4) { // Ab is how a word starts
			turns++
		}
		n, seen, last = n+1, seen|class, class
	}
	return n >= 10 && seen == 7 && turns*4 >= n
}

var authScheme = regexp.MustCompile(`^(?i:bearer|basic|token|bot|apikey)[ \t]+`)

// namedValue is the length of the credential at the start of v, the text
// after name, or 0.
func namedValue(name, v string) int {
	kind := secretName(name)
	if kind == notSecret {
		return 0
	}
	at := 0
	if m := authScheme.FindStringIndex(v[:min(len(v), 16)]); m != nil {
		at = m[1]
	}
	rest := v[at:]
	const ends = " \t\r\n\"',;<>`\\|"
	n := strings.IndexAny(rest[:min(len(rest), maxNamed)], ends)
	if n < 0 {
		n = min(len(rest), maxNamed)
	}
	value := strings.TrimRight(rest[:n], ".*")
	if !strings.Contains(value, "(") {
		value = strings.TrimRight(value, ")")
	}
	switch {
	case !random(value) && (kind != password || len(value) < 6 || !strings.ContainsAny(value, "0123456789!@#%^&")),
		reference(value) || placeholder(value),
		uuid.MatchString(value) && strings.HasSuffix(strings.ToLower(name), "auth"), // whose, not what
		call.MatchString(rest[:min(len(rest), n+1)]),                                // f(a, …
		// Authorization: AWS4-HMAC-SHA256 Credential=…: a scheme, not a value.
		strings.HasPrefix(value, "AWS4-HMAC"),
		// A spec, such as docker's --secret id=npm,src=.npmrc.
		kind != password && strings.Contains(strings.TrimRight(value, "="), "=") && !strings.HasPrefix(value, "="):
		return 0
	case n < maxNamed:
		if kind == password && n < len(rest) && len(value) == n && strings.IndexByte(",;", rest[n]) >= 0 {
			// More of it, unless the next one starts here: a=b;c=d.
			if more := until(rest[n+1:min(len(rest), n+1+maxNamed)], ends); len(more) >= 3 && !strings.ContainsAny(more, "=:") {
				return at + n + 1 + len(more)
			}
		}
		return at + len(value)
	}
	// A long one is judged by its start.
	return at + len(until(rest, ends))
}

type nameKind int

const (
	notSecret nameKind = iota
	secret
	password
)

var (
	camel     = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	wordSplit = regexp.MustCompile(`[^a-z0-9]+`)
	keyWords  = map[string]bool{"api": true, "private": true, "secret": true, "access": true, "auth": true, "signing": true,
		"encryption": true, "master": true, "service": true, "account": true, "shared": true, "session": true, "admin": true, "license": true}
)

// secretName reads a name's last words: client_secret, x-api-key, authToken
// and STRIPE_KEY name a credential; token_url, max_tokens and sort_key not.
func secretName(name string) nameKind {
	if len(name) < 2 || len(name) > 100 {
		return notSecret
	}
	words := wordSplit.Split(strings.Trim(strings.ToLower(camel.ReplaceAllString(name, "${1}_${2}")), "_.-"), -1)
	last := words[len(words)-1]
	for last != "" && len(words) > 1 && strings.Trim(last, "0123456789") == "" { // TOKEN_2
		words = words[:len(words)-1]
		last = words[len(words)-1]
	}
	switch last {
	case "password", "passwd", "passphrase", "passcode", "pwd", "pass", "pw", "pin":
		if last == "pin" && len(words) == 1 {
			return notSecret
		}
		return password
	case "token", "secret", "secrets", "credential", "credentials", "cookie", "jwt", "authorization", "bearer", "apikey", "authtoken", "auth":
		return secret
	case "key", "keys":
		if len(words) > 1 && (keyWords[words[len(words)-2]] || name == strings.ToUpper(name)) {
			return secret
		}
	}
	for _, end := range []string{"password", "passwd", "token", "secret", "apikey", "secretkey", "accesskey", "privatekey"} {
		if len(last) > len(end) && strings.HasSuffix(last, end) {
			return secret
		}
	}
	return notSecret
}

func paramSecret(name string) bool {
	switch strings.ToLower(name) {
	case "sig", "signature", "key", "code", "auth", "x-amz-credential", "x-amz-signature":
		return true
	}
	return secretName(name) != notSecret
}

// random says v looks generated: 8 or more characters with a digit among
// letters, or 24 or more mixing cases as base64 does.
func random(v string) bool {
	v = strings.TrimRight(v, "=")
	if len(v) < minSecret {
		return false
	}
	var digit, upper, lower bool
	for _, r := range v {
		digit = digit || r >= '0' && r <= '9'
		upper = upper || r >= 'A' && r <= 'Z'
		lower = lower || r >= 'a' && r <= 'z'
	}
	return digit && (upper || lower) || upper && lower && len(v) >= 24 && !strings.Contains(v, "/")
}

// mixed says v has digits and both cases, as 40 random base64 characters do
// and a hash or a path does not.
func mixed(v string) bool {
	return strings.ContainsAny(v, "0123456789") && strings.ToLower(v) != v && strings.ToUpper(v) != v
}

var (
	// call is code: a.b(…, a.b}, f(x), fetch[. A lone word with a digit
	// before a bracket may be a password.
	call   = regexp.MustCompile(`^` + ident + `(?:` + member + ident + `)+!?[(\[{)}\]]|^[A-Za-z_$]+[(\[{]|^` + ident + `\([^)]*[),"']`)
	dotted = regexp.MustCompile(`^` + ident + `(?:` + member + ident + `)+$`)
	filled = regexp.MustCompile(`(?i)^(?:x+|\*+|•+|\.{3,}|…|your[\w-]*|example|changeme|password|secret|token|pass|redacted|masked|saved|test|user|n/a|todo)$`)
	date   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
	// ids is what people name things with: a file and its line, a ticket, a
	// CONSTANT_2, a go test, a kebab-case2 name.
	ids = regexp.MustCompile(`^(?:[\w.@-]*(?:/[\w.@-]+)*\.[a-z]{1,5}:\d+(?::\d+)?|[\w.@-]+(?:/[\w.@-]+)+\.[a-z]{1,5}|[A-Z]{2,10}-\d{1,7}|` +
		`[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+|(?:Test|Benchmark|Fuzz|Example)[A-Z_]\w*|[a-z]+\d{0,2}(?:-[a-z]+\d{0,2})+)$`)
	uuid        = regexp.MustCompile(`(?i)^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	numericUser = regexp.MustCompile(`[ =]\d+:$`)
	variable    = regexp.MustCompile(`^(?:[A-Z][A-Z0-9_]*|[a-z_][a-z0-9_]*|[A-Za-z_]+\d{0,2})$`)
)

const ident, member = `[A-Za-z_$][\w$]*`, `(?:!?\.|::|->|\?\.)`

// reference says v names a value rather than being one: a variable, a path,
// a URL, a call, an environment lookup, a date, an id.
func reference(v string) bool {
	switch {
	case v == "":
		return true
	case v[0] == '<', strings.HasPrefix(v, "${"), strings.HasPrefix(v, "$("), strings.HasPrefix(v, "{{"), strings.HasPrefix(v, "%("), strings.HasPrefix(v, "%{"):
		return true
	case strings.IndexByte("${@&!([", v[0]) >= 0:
		return variable.MatchString(v[1:]) || !generated(v)
	case strings.HasPrefix(v, "%3C") || strings.HasPrefix(v, "%3c"): // <token>, or one masked already
		return true
	case strings.Contains(v, "://"), strings.HasPrefix(v, "~/"), strings.HasPrefix(v, "./"), strings.HasPrefix(v, "../"):
		return true
	case v[0] == '/':
		return !(len(v) == 40 && mixed(v)) // an AWS secret may start with one
	}
	return strings.Contains(v, "${") || call.MatchString(v) || dotted.MatchString(v) && !jwtLike(v) || date.MatchString(v) || ids.MatchString(v)
}

// jwtLike says dotted v is encoded parts, not a.b.c in code.
func jwtLike(v string) bool {
	return slices.ContainsFunc(strings.Split(v, "."), func(p string) bool { return len(p) >= 16 && random(p) && mixed(p) })
}

func placeholder(v string) bool {
	return filled.MatchString(v) || strings.HasPrefix(strings.ToLower(v), "%3c") || strings.HasPrefix(v, "$") && !strings.ContainsAny(v[1:], "!#%^&*") && strings.ToUpper(v) == v ||
		strings.HasPrefix(v, "${") || strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") || strings.HasPrefix(v, "<") || strings.HasPrefix(v, "%(")
}
