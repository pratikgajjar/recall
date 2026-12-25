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
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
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
	// An argument after a flag, or to curl, reads as on its command line.
	type bracket struct {
		array             bool
		name, label, flag string
		curl              bool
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
			case strings.ContainsAny(s[:1], "{[") && secretName(name) == notSecret && json.Valid([]byte(s)):
				masked = string(JSON([]byte(s), with)) // a document kept as text
			case isKey:
				masked = Text(s, with)
			case top.label != "" && strings.EqualFold(name, "value"):
				masked = Value(top.label, s, with)
			default:
				masked = Value(name, s, with)
				before := ""
				if top.curl {
					before = `"curl", `
				}
				if top.flag != "" {
					before += `"` + top.flag + `", `
				}
				for _, line := range [][2]string{{before + `"`, `"`}, {top.flag + " ", ""}} {
					if before == "" || masked != s {
						break
					}
					if v, ok := strings.CutPrefix(Text(line[0]+s+line[1], with), line[0]); ok {
						masked = strings.TrimSuffix(v, line[1])
					}
				}
			}
			if masked != s {
				var enc bytes.Buffer // < and > stay: with may hold them
				e := json.NewEncoder(&enc)
				e.SetEscapeHTML(false)
				_ = e.Encode(masked)
				out = append(append(out, raw[at:i]...), bytes.TrimSuffix(enc.Bytes(), []byte("\n"))...)
				at = end
			}
		}
		if top.flag = ""; top.array && flagName.MatchString(s) {
			top.flag = s
		}
		top.curl = top.curl || top.array && len(s) < 200 && strings.HasSuffix(strings.TrimSuffix(s, ".exe"), "curl")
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
			next, _ := slices.BinarySearchFunc(found, at, func(f span, at int) int { return cmp.Compare(f.to, at+1) })
			hit := next < len(found) && found[next].from < at+len(plain)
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

// Cut returns s[from:to], a piece cut out of a longer text, with what the cut
// leaves unrecognizable of a credential replaced by with: half a token, or a
// value whose name stays behind. One the piece still shows whole stays as
// written, for a later Text to find. cutStart is Snippet's.
func Cut(s string, from, to int, with string, cutStart bool) string {
	found, piece := spans(s), s[from:to]
	if cutStart {
		found = merge(append(found, headSpans(s)...))
	}
	if len(found) == 0 {
		return piece
	}
	for i := range found {
		found[i] = span{max(found[i].from-from, 0), min(found[i].to, to) - from}
	}
	found = slices.DeleteFunc(found, func(f span) bool { return f.from >= f.to })
	own := spans(piece)
	lost := outside(found, own)
	// Hiding one can take what named another: its name, or the key id beside
	// it. Hide that too, until Text would find all that is left.
	for len(lost) > 0 {
		lost = merge(append(lost, touching(own, lost)...))
		out := replace(piece, lost, with)
		var left, moved []span
		at, shift := 0, 0
		for _, o := range own {
			for ; at < len(lost) && lost[at].to <= o.from; at++ {
				shift += len(with) - (lost[at].to - lost[at].from)
			}
			if at == len(lost) || o.to <= lost[at].from {
				left, moved = append(left, o), append(moved, span{o.from + shift, o.to + shift})
			}
		}
		gone := outside(moved, spans(out))
		if len(gone) == 0 {
			return out
		}
		for i, o := range left {
			if _, ok := slices.BinarySearchFunc(gone, moved[i].from, func(g span, at int) int { return cmp.Compare(g.from, at) }); ok {
				lost = append(lost, o)
			}
		}
		lost = merge(lost)
	}
	return piece
}

// outside is those of found that no one of in holds whole. Both are in order,
// none overlapping, as merge leaves them.
func outside(found, in []span) []span {
	var out []span
	at := 0
	for _, f := range found {
		for at < len(in) && in[at].to < f.to {
			at++
		}
		if at == len(in) || in[at].from > f.from {
			out = append(out, f)
		}
	}
	return out
}

// touching is those of own that one of lost hides in part.
func touching(own, lost []span) []span {
	var out []span
	at := 0
	for _, o := range own {
		for at < len(lost) && lost[at].to <= o.from {
			at++
		}
		if at < len(lost) && lost[at].from < o.to {
			out = append(out, o)
		}
	}
	return out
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

// pemGap is a line break or space inside a key, as text or as JSON's escape.
const pemGap = `(?:\s|\\[nr])`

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
	// An app's token is its id and a JWT, whose last part is no use alone.
	form(false, `ghs_\d+_eyJ(?:(?:`+brk+`?[\w-])*\.){0,2}[\w-]*`, "ghs_"),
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
	form(true, `sk_(?:car_\w{16,}|[0-9a-f]{40,})`, "sk_"), // two voice vendors
	form(true, `fc-[0-9a-f]{24,}`, "fc-"),                 // Firecrawl
	form(true, `NRAK-[A-Z0-9]{20,}`, "NRAK-"),
	form(true, `cf(?:ut|at|k)_\w{32,}`, "cfut_", "cfat_", "cfk_"), // Cloudflare
	form(true, `ph[xs]_\w{32,}`, "phx_", "phs_"),                  // PostHog; phc_ is public
	form(true, `rt_[\w.-]{40,}`, "rt_"),                           // OpenAI refresh
	form(true, `m0-[A-Za-z0-9]{30,}`, "m0-"),
	form(true, `e2b_[0-9a-f]{32,}`, "e2b_"),
	form(true, `r8_[A-Za-z0-9]{30,}`, "r8_"),
	form(true, `pplx-[A-Za-z0-9]{32,}`, "pplx-"),
	form(true, `hv[sbr]\.[\w-]{20,}`, "hvs.", "hvb.", "hvr."),
	form(true, `AGE-SECRET-KEY-1[A-Z0-9]{40,}`, "AGE-SECRET-KEY-1"),
	form(false, `pypi-[\w-]{40,}`, "pypi-"),
	form(false, `dop_v1_[0-9a-f]{32,}`, "dop_v1_"),
	form(false, `tskey-[a-z]+-[\w-]{12,}`, "tskey-"),
	form(false, `shp(?:at|ss)_[0-9a-fA-F]{24,}`, "shpat_", "shpss_"),
	form(false, `sntry[su]_[\w+/=]{24,}`, "sntrys_", "sntryu_"),
	form(false, `:(AA[\w-]{33})\b`, ":AA"), // Telegram bot
	form(false, `discord(?:app)?\.com/api/webhooks/\d+/([\w-]{20,})`, "discord.com/api/webhooks/", "discordapp.com/api/webhooks/"),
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

// userFlag reads the u at s[i] as part of a flag that takes user:password
// (-u, -U, --user, --proxy-user, or curl's cluster -sSu): where its value
// starts, or 0, and whether curl is on its command.
func userFlag(s string, i int) (value int, curl bool) {
	dash, end := i, i+1 // the flag is s[dash:end]
	switch {
	case strings.HasSuffix(s[:i], "--proxy-"): // curl takes --proxy-u for it
		dash = i - len("--proxy-")
		for end < len(s) && end-i < 4 && s[end] == "user"[end-i] {
			end++
		}
	case strings.HasPrefix(s[i:], "user") && strings.HasSuffix(s[:i], "-"):
		dash, end = i-1, i+4
		if strings.HasSuffix(s[:dash], "-") {
			dash--
		}
	default: // the flags before it take no value
		for dash > 0 && i-dash < 24 && strings.IndexByte("#012346aBfgGiIjJklLMnNOpqRsSvVZ", s[dash-1]) >= 0 {
			dash--
		}
		if dash--; dash < 0 || s[dash] != '-' {
			return 0, false
		}
	}
	if dash > 0 && strings.IndexByte(" \t\r\n\"'`([{;,|&", s[dash-1]) < 0 {
		return 0, false
	}
	quoted := dash > 0 && strings.IndexByte("\"'", s[dash-1]) >= 0
	line := s[max(0, dash-500):dash]
	for at := len(line); !quoted && at > 0; { // the command, over its continued lines
		if at = strings.LastIndexByte(line[:at], '\n'); at >= 0 && !strings.HasSuffix(strings.TrimSuffix(line[:at], "\r"), `\`) {
			line = line[at+1:]
			break
		}
	}
	curl = strings.Contains(line, "curl") || strings.Contains(line, "CURL")
	if dash+1 < i && s[dash+1] != '-' && !curl {
		return 0, false
	}
	if end >= len(s) {
		return 0, false
	}
	if quoted && s[end] == s[dash-1] { // "-u", "bob:…" or '-u' 'bob:…'
		end++
		for end < len(s) && strings.IndexByte(", \t\r\n", s[end]) >= 0 {
			end++
		}
		return end, curl
	}
	if strings.IndexByte(" \t=\"'", s[end]) < 0 && (end != i+1 || !curl && (dash == 0 || s[dash-1] != ' ' || dash+1 != i)) {
		return 0, false // -ubob:password is curl's
	}
	return end + len(blank.FindString(s[end:min(len(s), end+100)])), curl
}

var numericUser = regexp.MustCompile(`[ =]\d+:$`) // docker run -u 1000:1000

var flagName = regexp.MustCompile(`^-[\w-]{1,40}$`)

// blank is what parts a flag from its value: a line may go on after a \,
// and unescape writes its \r\n as two \n.
var blank = regexp.MustCompile(`^(?:[ \t=]|\\[\r\n]?\n)*`)

// userPassword is the password in the user:password at s[at:], a shell word:
// quoted, or in part ("$USER":password, 'bob:'password).
func userPassword(s string, at int, curl bool) (from, to int) {
	const quotes = "\"'"
	limit := min(len(s), at+window)
	isQuote := func(i int) bool { return i < limit && strings.IndexByte(quotes, s[i]) >= 0 }
	if at < limit && s[at] == '$' && isQuote(at+1) { // $'bob:…'
		at++
	}
	var q byte
	if isQuote(at) {
		q = s[at]
		at++
	}
	user, quoted, spaced := at, q != 0, false
word:
	for ; ; at++ {
		if at >= limit || s[at] == '\n' {
			return 0, 0
		}
		switch c := s[at]; {
		case c == ':':
			break word
		case c == ' ' || c == '\t':
			if q == 0 {
				return 0, 0
			}
			spaced = true
		case c == '\\' && q == 0 && at+1 < limit && s[at+1] == ' ': // Bob\ Smith
			at++
		case isQuote(at) && c == q && at+1 < limit && s[at+1] == ':':
			q, spaced = 0, false
		case isQuote(at) && (q == 0 || c == q || at+1 >= limit || !isWord(rune(s[at-1])) || !isWord(rune(s[at+1]))): // o'brien
			return 0, 0
		}
	}
	name := s[user:at]
	if strings.HasPrefix(name, "+") && strings.Contains(name, "%") {
		return 0, 0 // date -u +%H:%M
	}
	if name != "" && !quoted && !curl && strings.Trim(name, "0123456789") == "" && strings.IndexByte(" =", s[user-1]) >= 0 {
		return 0, 0 // docker run -u 1000:1000
	}
	at++
	if isQuote(at) && s[at] == q { // 'bob:'password
		q = 0
		at++
	}
	if q == 0 && isQuote(at) {
		at++
	}
	to = limit
	if n := strings.IndexAny(s[at:limit], " \t\r\n"+quotes); n >= 0 {
		to = at + n
	}
	if spaced && (to >= len(s) || s[to] != q) {
		return 0, 0 // a sentence
	}
	return at, to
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
	pemOpen   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:` +
		// Header lines, then the body on a new line, or after a space where a key's lines were joined.
		`(?:` + pemGap + `*(?:Proc-Type|DEK-Info|Version|Comment|Hash|Charset|MessageID):(?:[^\r\n\\-]|-{1,4}[^\r\n\\-]|\\[^nr])*?-{0,4})+` + // up to a -----: the next key's
		`(?:[ \t]*(?:[\r\n]|\\[nr])((?:` + pemGap + `*[A-Za-z0-9+/=]{4,})+)|[ \t]+([A-Za-z0-9+/=]{40,}(?:` + pemGap + `*[A-Za-z0-9+/=]{4,})*))|` +
		`((?:` + pemGap + `*[A-Za-z0-9+/=]{4,})+))`)
	pemEnd  = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY`)
	pemBody = regexp.MustCompile(`(?:[A-Za-z0-9+/]{60,76}\r?\n){3,}[A-Za-z0-9+/=]*`)
	// userinfo is a URL's user and password. The password may hold a bare #
	// or ?, which a port does not: http://host:3000?email=a@b has none.
	userinfo = regexp.MustCompile(`^://([^\s/:@"'<>|]*):([^\s/@"'<>|]+)@[^\s@]`)
	scheme   = regexp.MustCompile(`^(?i:asic|earer)(?:\s|\\?["'\x60]|\+|%20|:)+([\w.~+/%=-]+(?:\r?\n[ \t]*[A-Za-z0-9+/=]+)*)`)
	userPair = regexp.MustCompile(`^(?:-u|-user)[ =]*["']?[^\s:"'+][^\s:"']*:([^\s"']+)`)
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
func spans(s string) []span { return look(s, 0) }

// look is spans for a text found inside depth others.
func look(s string, depth int) []span {
	if len(s) < minSecret {
		return nil
	}
	out := append(strong(s, 0), named(s)...)
	// A mark inside a token hides it, and so does one that ends in a letter
	// in front of it. Look without them, and with a space for each.
	if marks := hidden.FindAllStringIndex(s, -1); len(marks) > 0 {
		for _, with := range []string{"", " "} {
			v := seen(s, marks, func(string) string { return with })
			out = append(out, v.back(append(strong(v.text, 0), named(v.text)...))...)
		}
	}
	// JSON kept as text: a / may be \/ there, and a line break or a quote is
	// an escape. Look at what it says, and never cut an escape in two.
	if strings.Contains(s, `\`) {
		if marks := escape.FindAllStringIndex(s, -1); len(marks) > 0 {
			if depth < 3 {
				v := seen(s, marks, unescape)
				out = append(out, v.back(look(v.text, depth+1))...)
			}
			out = uncut(merge(out), marks)
		}
	}
	return merge(out)
}

var escape = regexp.MustCompile(`\\(?:["\\/bfnrt]|u[0-9a-fA-F]{4})`)

func unescape(e string) string {
	switch e[1] {
	case 'n', 'r':
		return "\n"
	case 't', 'b', 'f':
		return " "
	case 'u':
		n, _ := strconv.ParseUint(e[2:], 16, 32)
		return string(rune(n))
	}
	return e[1:]
}

// uncut moves an end of a span that stands inside an escape out of it, and
// drops one that is then too short to be more than a number.
func uncut(found []span, escapes [][]int) []span {
	inside := func(i int) []int {
		n, ok := slices.BinarySearchFunc(escapes, i, func(e []int, i int) int { return e[0] - i })
		if ok || n == 0 || i >= escapes[n-1][1] {
			return nil
		}
		return escapes[n-1]
	}
	out := found[:0]
	for _, f := range found {
		if e := inside(f.from); e != nil {
			if f.from = e[1]; f.to-f.from < 6 {
				continue
			}
		}
		if e := inside(f.to); e != nil {
			f.to = e[0]
		}
		out = append(out, f)
	}
	return out
}

// view is a text with some parts replaced, and where each piece of it came
// from.
type view struct {
	text   string
	pieces []piece
}

type piece struct {
	at       int // in the view
	from, to int // in the source
	replaced bool
}

func seen(s string, parts [][]int, with func(string) string) view {
	var b strings.Builder
	var v view
	at := 0
	add := func(from, to int, text string, replaced bool) {
		if text != "" {
			v.pieces = append(v.pieces, piece{b.Len(), from, to, replaced})
			b.WriteString(text)
		}
	}
	for _, m := range parts {
		add(at, m[0], s[at:m[0]], false)
		add(m[0], m[1], with(s[m[0]:m[1]]), true)
		at = m[1]
	}
	add(at, len(s), s[at:], false)
	v.text = b.String()
	return v
}

// back gives spans of the view as spans of its source.
func (v view) back(found []span) []span {
	in := func(i int) piece {
		n, ok := slices.BinarySearchFunc(v.pieces, i, func(p piece, i int) int { return p.at - i })
		if !ok {
			n--
		}
		return v.pieces[n]
	}
	out := make([]span, 0, len(found))
	for _, f := range found {
		if f.to <= f.from {
			continue
		}
		a, b := in(f.from), in(f.to-1)
		from, to := a.from, b.to
		if !a.replaced {
			from += f.from - a.at
		}
		if !b.replaced {
			to = b.from + f.to - b.at
		}
		out = append(out, span{from, to})
	}
	return out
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
				for g := 2; g < len(m); g += 2 { // the body, in the one group that matched
					if m[g] >= 0 && len(strings.TrimSpace(s[m[g]:m[g+1]])) >= 16 {
						add(m[g], m[g+1])
					}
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
		name, v := s[from:i], until(s[i+1:min(len(s), i+1+window)], paramEnds)
		if strings.EqualFold(name, "x-amz-signature") && v != "" || paramSecret(name) && random(v) && !reference(v) && !(uuid.MatchString(v) && secretName(name) == notSecret) {
			return add(i+1, i+1+len(until(s[i+1:], paramEnds)))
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
				if v = until(v, "\r\n"); basicPair(v) { // the next line is not its own
					return add(from, from+len(v))
				}
				return 0
			}
			if v = strings.TrimRight(until(v, "\r\n"), "."); random(v) && !reference(v) {
				return add(from, from+len(v))
			}
			return 0
		})
	}
	for _, name := range []string{" -u", "-user"} { // any flag that starts so: --userpwd=bob:…
		each(s, name, func(i int) int {
			if name == "-user" && (s[i-min(i, 1)] != '-' || i > 1 && !strings.ContainsAny(s[i-2:i-1], " \t\n'\"`(")) {
				return 0 // -webkit-user-select: none
			}
			i += strings.IndexByte(name, '-')
			if f, ok := at(userPair, s[i:]); ok && random(s[i+f.from:i+f.to]) && !reference(s[i+f.from:i+f.to]) && !numericUser.MatchString(s[i:i+f.from]) {
				return add(i+f.from, i+f.to)
			}
			return 0
		})
	}
	for _, lit := range []string{"u", "U"} {
		each(s, lit, func(i int) int {
			if at, curl := userFlag(s, i); at > 0 {
				if from, to := userPassword(s, at, curl); to > from && random(s[from:to]) && !reference(s[from:to]) {
					return add(from, to)
				}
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
	var joined strings.Builder
	to := from
	for i, l := range lines {
		text := strings.TrimSpace(l)
		if i > 0 && len(strings.TrimSpace(lines[i-1])) < 60 {
			break
		}
		joined.WriteString(text)
		to = from + strings.Index(v[to-from:], text) + (to - from) + len(text)
	}
	return joined.String(), to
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
		to = len(strings.TrimRight(s[max(done, to-8):to], marks+"]")) + max(done, to-8)
		from := to
		for from > done && to-from <= 100 && (isWord(rune(s[from-1])) || strings.IndexByte("_.-", s[from-1]) >= 0) {
			from--
		}
		if from == to || secretName(s[from:to]) == notSecret {
			continue
		}
		name := s[from:to]
		if s[i] == ':' && from > 0 && s[from-1] == ':' && (from < 2 || s[from-2] != ':') && secretName(name) != password { // an emoji's :name:
			continue
		}
		if s[i] == ':' && name == "PASS" && !generated(until(strings.TrimLeft(s[i+1:min(len(s), i+maxNamed)], " \t"), " \t\r\n/")) {
			continue // a test's: --- PASS: TestX2
		}
		at := i + 1
		if at < len(s) && (s[i] == ':' && s[at] == '=' || s[i] == '=' && s[at] == '>') {
			at++
		}
		begin := at
		for at < len(s) && (strings.IndexByte("\"'`*_ \t", s[at]) >= 0 || s[at] == '\\' && opensQuote(s[at:])) {
			at++
		}
		if strings.ContainsAny(s[to:i], "\"'") && !strings.ContainsAny(s[begin:at], "\"'`") && bare.MatchString(s[at:min(len(s), at+40)]) {
			continue // JSON: a number is a count, or a result
		}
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
		if m == nil { // no other -- in a long name has its value in reach
			end := i
			for end < len(s) && (isWord(rune(s[end])) || s[end] == '_' || s[end] == '-') {
				end++
			}
			return end - window
		}
		// The word may go on past the value: --token x;next, --token x|next.
		if n := namedValue(s[i+m[2]:i+m[3]], s[i+m[4]:i+m[5]]); n > 0 {
			out = append(out, span{i + m[4], i + m[4] + n})
		}
		return i + m[3]
	})
	for _, c := range commands {
		if !strings.Contains(s, c.has) {
			continue
		}
		for _, m := range c.re.FindAllStringSubmatchIndex(s, -1) {
			v := s[m[2]:m[3]]
			if pairs := cookies(v); c.has == "curl" {
				for _, p := range pairs {
					out = append(out, span{m[2] + p.from, m[2] + p.to})
				}
			} else if (random(v) || strings.ContainsAny(v, "0123456789!@#%^&")) && !reference(v) && !placeholder(v) {
				out = append(out, span{m[2], m[3]})
			}
		}
	}
	if strings.Contains(s, "value:") { // a Kubernetes env entry
		for _, m := range envEntry.FindAllStringSubmatchIndex(s, -1) {
			if whole(secretName(s[m[2]:m[3]]), s[m[4]:m[5]]) {
				out = append(out, span{m[4], m[5]})
			}
		}
	}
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

// commands take a password with no name beside it.
var commands = []struct {
	has string
	re  *regexp.Regexp
}{
	{"sshpass", regexp.MustCompile(`sshpass[ \t]+-p[ \t]*["']?([^\s"'\\]{4,})`)},
	{"mysql", regexp.MustCompile(`mysql\w*[ \t][^\n|;]{0,200}?[ \t]?-p["']?([^\s"'\\]{6,})`)},
	{"redis-cli", regexp.MustCompile(`redis-cli[ \t][^\n|;]{0,200}?[ \t]?-a[ \t]+["']?([^\s"'\\]{6,})`)},
	{"login", regexp.MustCompile(`(?m)login[ \t]+\S{1,100}\s+password[ \t]+([^\s"'\\,;<>{}]{6,})[ \t]*(?:$|["'\\])`)}, // .netrc
	{"curl", regexp.MustCompile(`curl[ \t][^\n|]{0,500}?[ \t]?(?:-b|--cookie)[ \t=]+["']?([^"'\\\n]+)`)},
}

var envEntry = regexp.MustCompile(`name:[ \t]*["']?([\w.-]{2,100})["']?[ \t]*\r?\n[ \t]*value:[ \t]*["']?([^\s"']{6,512})`)

var bare = regexp.MustCompile(`^(?:-?\d[\d.eE+-]*|true|false|null)\s*[,}\]]`)

// opensQuote says s starts with an escaped quote, however often escaped.
func opensQuote(s string) bool {
	s = strings.TrimLeft(s[:min(len(s), 16)], `\`)
	return s != "" && strings.IndexByte("\"'`", s[0]) >= 0
}

// quoted is the value that opens with a quote at s[at:], up to the same
// quote on its line, and where it starts.
func quoted(s string, at int) (int, string) {
	for at < len(s) && (s[at] == ' ' || s[at] == '\t' || s[at] == '*' || s[at] == '_' || s[at] == '[') {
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
		head := s[max(0, i-100):i]
		name := strings.ToLower(head[strings.LastIndexAny(head, "; \t")+1:])
		if name == "" || name == "expires" || name == "path" || name == "domain" || !random(v) || len(v) < 12 || reference(v) {
			return i + 1 + len(v)
		}
		out = append(out, span{i + 1, i + 1 + len(v)})
		return i + 1 + len(v)
	})
	return out
}

// whole says v, all of it the value of a name of this kind, is a credential:
// punctuation in it ends nothing.
func whole(kind nameKind, v string) bool {
	if strings.Contains(v, `\u`) { // judged by what it says
		v = escape.ReplaceAllStringFunc(v, unescape)
	}
	switch {
	case kind == notSecret || len(v) < 6 || placeholder(v) || reference(v) || uuid.MatchString(v) || kind != password && kebab.MatchString(v):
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

// scattered says one word of 10 or more characters has digits in three places
// or more, as no name does.
func scattered(v string) bool {
	v = strings.TrimLeft(v, "$@&!([{")
	return len(v) >= 10 && !strings.ContainsAny(v, " \t_-./") && len(digitRuns.FindAllString(v, 3)) == 3
}

var digitRuns = regexp.MustCompile(`\d+`)

const paramEnds = " \t\r\n&\"'<>|\\`)"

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
	if !strings.ContainsAny(value, "{[") { // the end of what holds it
		value = strings.TrimRight(value, "}]")
	}
	fields := kind != password && strings.Contains(strings.TrimRight(value, "="), "=") && value[0] != '='
	if fields { // an & before the = that ends base64 is part of it
		if m := nextParam.FindStringIndex(value); m != nil {
			value, n = value[:m[0]], m[0]
		}
	}
	switch {
	case !random(value) && (kind != password || len(value) < 6 || !strings.ContainsAny(value, "0123456789!@#%^&")),
		reference(value) || placeholder(value) || kind != password && kebab.MatchString(value),
		uuid.MatchString(value) && strings.HasSuffix(strings.ToLower(name), "auth"), // whose, not what
		call.MatchString(rest[:min(len(rest), n+1)]),                                // f(a, …
		// Authorization: AWS4-HMAC-SHA256 Credential=…: a scheme, not a value.
		strings.HasPrefix(value, "AWS4-HMAC"),
		fields && spec(value):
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

var (
	nextParam = regexp.MustCompile(`&[\w.-]+=`) // a link's or a form's next name
	notAlnum  = regexp.MustCompile(`[^A-Za-z0-9]+`)
)

// spec says v is fields, such as docker's --secret id=npm,src=.npmrc: what
// stands before its first = is a name, not a credential run into the next one.
func spec(v string) bool {
	field, _, more := strings.Cut(strings.TrimRight(v, "="), "=")
	return more && !generated(field) && !uuid.MatchString(field) &&
		!slices.ContainsFunc(notAlnum.Split(field, -1), func(w string) bool { return len(w) >= 16 && random(w) })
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
	// CONSTANT_2, a go test. A kebab-case2 name is one too, but a passphrase
	// looks the same.
	ids = regexp.MustCompile(`^(?:[\w.@-]*(?:/[\w.@-]+)*\.[a-z]{1,5}:\d+(?::\d+)?|[\w.@-]+(?:/[\w.@-]+)+\.[a-z]{1,5}|[A-Z]{2,10}-\d{1,7}|` +
		`[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+|(?:Test|Benchmark|Fuzz|Example)[A-Z_]\w*(?:/.*)?)$`)
	kebab = regexp.MustCompile(`^[a-z]+\d{0,2}(?:-[a-z]+\d{0,2})+$`)
	uuid  = regexp.MustCompile(`(?i)^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	// measure is a result, not a password: ≥95%, 12/15, 10:30:05.
	measure  = regexp.MustCompile(`^(?:\d*\.\d+|[\d.]+:[\d:]+|[≥≤<>~±+]*\d[\d.,]*%|[≥≤~±]+\d[\d.,]*|\d+/\d+|\d+(?::\d+)+)$`)
	variable = regexp.MustCompile(`^(?:[A-Z][A-Z0-9_]*|[a-z_]+\d{0,3}[a-z_]*|[A-Za-z_]+\d{0,2})$`)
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
		return variable.MatchString(v[1:]) || dotted.MatchString(v[1:]) || !generated(v) && !scattered(v)
	case strings.HasPrefix(v, "%3C") || strings.HasPrefix(v, "%3c"): // <token>, or one masked already
		return true
	case strings.Contains(v, "://"), strings.HasPrefix(v, "~/"), strings.HasPrefix(v, "./"), strings.HasPrefix(v, "../"):
		return true
	case v[0] == '/':
		return !(len(v) == 40 && mixed(v)) // an AWS secret may start with one
	}
	return strings.Contains(v, "${") || call.MatchString(v) || dotted.MatchString(v) && !jwtLike(v) || date.MatchString(v) || ids.MatchString(v) || measure.MatchString(v)
}

// jwtLike says dotted v is encoded parts, not a.b.c in code.
func jwtLike(v string) bool {
	return slices.ContainsFunc(strings.Split(v, "."), func(p string) bool { return len(p) >= 16 && random(p) && mixed(p) })
}

func placeholder(v string) bool {
	return filled.MatchString(v) || strings.HasPrefix(strings.ToLower(v), "%3c") || strings.HasPrefix(v, "$") && !strings.ContainsAny(v[1:], "!#%^&*") && strings.ToUpper(v) == v ||
		strings.HasPrefix(v, "${") || strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") || strings.HasPrefix(v, "<") || strings.HasPrefix(v, "%(")
}
