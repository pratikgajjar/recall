package mask

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b64   = alnum + "+/"
	hexa  = "0123456789abcdef"
	caps  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

// made returns n made-up characters, always the same for a seed. Tokens are
// built here, never written out, so no scanner takes one for real.
func made(seed int64, class string, n int) string {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = class[r.Intn(len(class))]
	}
	b[n/2], b[n/3], b[n/4] = '7', 'K', 'q' // every class a look asks for
	if class == hexa {
		b[n/3], b[n/4] = 'a', 'f'
	}
	if class == caps {
		b[n/4] = 'Q'
	}
	return string(b)
}

// raw is v as Slack's API writes JSON.
func raw(v any) string {
	b, _ := json.Marshal(v)
	var out strings.Builder
	for _, r := range strings.ReplaceAll(string(b), "/", `\/`) {
		if r > 126 {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func enc(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func pem(kind string) (block, body string) {
	var b strings.Builder
	for i := range 12 {
		b.WriteString(made(int64(100+i), b64, 64) + "\n")
	}
	body = b.String()
	return "-----BEGIN " + kind + "-----\n" + body + "-----END " + kind + "-----", body
}

// tokens are made-up credentials that need no name beside them.
func tokens() map[string]string {
	return map[string]string{
		"github":         "ghp_" + made(1, alnum, 36),
		"github app":     "ghs_" + made(2, alnum, 36),
		"github app jwt": "ghs_123456_eyJ" + made(60, alnum, 30) + ".eyJ" + made(61, alnum, 200) + "." + made(62, alnum, 86),
		"voice key":      "sk_car_" + made(63, alnum, 22),
		"elevenlabs":     "sk_" + made(64, hexa, 48),
		"firecrawl":      "fc-" + made(65, hexa, 32),
		"new relic":      "NRAK-" + made(66, caps, 27),
		"cloudflare":     "cfut_" + made(67, alnum, 48),
		"posthog":        "phx_" + made(68, alnum, 43),
		"openai refresh": "rt_" + made(69, alnum, 87),
		"memory":         "m0-" + made(70, alnum, 40),
		"e2b":            "e2b_" + made(71, hexa, 40),
		"replicate":      "r8_" + made(72, alnum, 37),
		"perplexity":     "pplx-" + made(73, alnum, 48),
		"vault":          "hvs." + made(74, alnum, 90),
		"age":            "AGE-SECRET-KEY-1" + made(75, caps, 58),
		"github cut":     "ghp_" + made(3, alnum, 14),
		"github fine":    "github_pat_" + made(4, alnum, 22) + "_" + made(5, alnum, 59),
		"aws id":         "AKIA" + made(6, caps, 16),
		"aws session id": "ASIA" + made(7, caps, 16),
		"slack bot":      "xoxb-" + "123456789012-1234567890123-" + made(8, alnum, 24),
		"slack user":     "xoxp-" + "123456789012-123456789012-1234567890123-" + made(9, hexa, 32),
		"slack browser":  "xoxc-" + "123456789012-123456789012-1234567890123-" + made(10, hexa, 64),
		"slack app":      "xapp-1-A0123456789-1234567890123-" + made(11, hexa, 64),
		"slack config":   "xoxe.xoxp-1-" + made(12, alnum, 60),
		"google":         "AIza" + made(13, alnum, 35),
		"google oauth":   "ya29." + made(14, alnum, 60),
		"anthropic":      "sk-ant-api03-" + made(15, alnum+"-_", 93) + "AA",
		"openai":         "sk-proj-" + made(16, alnum+"-_", 120),
		"openai old":     "sk-" + made(17, alnum, 48),
		"stripe":         "sk_live_" + made(18, alnum, 24),
		"linear":         "lin_api_" + made(19, alnum, 40),
		"jwt":            "eyJhbGciOiJIUzI1NiJ9.eyJ" + made(20, alnum, 40) + "." + made(21, alnum, 43),
		"npm":            "npm_" + made(22, alnum, 36),
		"sendgrid":       "SG." + made(23, alnum, 22) + "." + made(24, alnum, 43),
	}
}

// Every token is masked whatever stands around it, and nothing of it is left.
func TestTokens(t *testing.T) {
	around := []string{
		"%s", "here: %s.", "use `%s` please", "*%s*", "<https://x.dev/a?b=%s|link>", "a\n%s\nb", "\\n%s\\n", "(%s)", "\"%s\"",
		"TOKEN=%s", "export GH=\"%s\" && x", "%%20%s", "https://%s@github.com/o/r", "Authorization: Bearer %s", "«%s»",
	}
	for name, tok := range tokens() {
		for _, a := range around {
			in := strings.Replace(strings.ReplaceAll(a, "%%", "%"), "%s", tok, 1)
			got := Text(in, "<masked>")
			if leaks(got, tok) || !strings.Contains(got, "<masked>") {
				t.Errorf("%s in %q: %q", name, a, got)
			}
			if again := Text(got, "<masked>"); again != got {
				t.Errorf("%s in %q masked twice: %q, then %q", name, a, got, again)
			}
		}
	}
}

// leaks says got still shows 10 characters in a row of tok's random part.
func leaks(got, tok string) bool {
	tail := tok[min(len(tok)/3, 12):]
	for i := 0; i+10 <= len(tail); i++ {
		if strings.Contains(got, tail[i:i+10]) {
			return true
		}
	}
	return false
}

func TestEncodedAndSplit(t *testing.T) {
	gh := "ghp_" + made(1, alnum, 36)
	pw := made(30, alnum, 16)
	basic := enc("x-access-token:" + gh)
	aws := made(31, b64, 40)
	key, keyBody := pem("RSA PRIVATE KEY")
	ssh, sshBody := pem("OPENSSH PRIVATE KEY")
	pgp, pgpBody := pem("PGP PRIVATE KEY BLOCK")
	an, sl := tokens()["anthropic"], tokens()["slack bot"]
	long := enc("x-access-token:" + "github_pat_" + made(4, alnum, 82))
	cases := map[string]struct{ in, tok string }{
		"basic header":          {"curl -H 'Authorization: Basic " + basic + "' x", basic},
		"basic git config":      {`git -c http.extraheader="AUTHORIZATION: basic ` + basic + `" fetch`, basic},
		"basic no name":         {"it sent Basic " + basic + " and failed", basic},
		"basic word password":   {"Authorization: Basic " + enc("deploy:correct-horse"), enc("deploy:correct-horse")},
		"basic no user":         {"Authorization: Basic " + enc(":"+pw), enc(":" + pw)},
		"basic key as user":     {"Authorization: Basic " + enc("rk_"+pw+":"), enc("rk_" + pw + ":")},
		"basic json escaped":    {`{\"Authorization\":\"Basic ` + basic + `\"}`, basic},
		"basic percent":         {"h=Basic%20" + url.QueryEscape(basic), basic},
		"basic wrapped":         {"Authorization: Basic " + long[:76] + "\n" + long[76:] + "\nnext line", long},
		"base64 alone":          {"payload " + basic + " end", basic},
		"base64 twice":          {"payload " + enc(basic) + " end", enc(basic)},
		"base64url":             {"p=" + base64.RawURLEncoding.EncodeToString([]byte("token ~~~ "+gh)), base64.RawURLEncoding.EncodeToString([]byte("token ~~~ " + gh))},
		"base64 of a key":       {"KEY_B64: " + enc(key), enc(key)},
		"percent prefix":        {"q=" + strings.Replace(gh, "_", "%5F", 1), gh},
		"split by newline":      {"ghp_" + gh[4:20] + "\n" + gh[20:] + "\nnext", gh},
		"split by indent":       {"  " + gh[:9] + "\n    " + gh[9:], gh},
		"split by continuation": {gh[:20] + "\\\n" + gh[20:], gh},
		"concatenated":          {`t = "` + gh[:20] + `" + "` + gh[20:] + `"`, gh},
		"concatenated python":   {"t = ('" + gh[:20] + "'\n     '" + gh[20:] + "')", gh},
		"anthropic split":       {an[:60] + "\n" + an[60:] + "\nnext", an},
		"slack split":           {sl[:30] + "\" +\n  \"" + sl[30:], sl},
		"zero width":            {gh[:12] + "\u200b" + gh[12:24] + "\u2060" + gh[24:] + " after", gh},
		"soft hyphen first":     {"g\u00adhp_" + gh[4:], gh},
		"url password":          {"postgres://app:" + pw + "@db:5432/x", pw},
		"url password percent":  {"postgres://app:%21" + pw + "@db/x", pw},
		"url password hash":     {"postgres://app:Xk#" + pw + "@db/x", pw},
		"url password dollar":   {"redis://:$" + pw + "@cache:6379", pw},
		"signed url":            {"https://b.s3.amazonaws.com/o?X-Amz-Expires=60&amp;X-Amz-Signature=" + made(32, hexa, 64) + "&x=1", made(32, hexa, 64)},
		"url token param":       {"<https://x.dev/cb?access_token=" + pw + "|open>", pw},
		"slack webhook":         {"https://hooks.slack.com/services/T0123/B0123/" + made(33, alnum, 24), made(33, alnum, 24)},
		"aws secret by name":    {"aws_secret_access_key = " + aws, aws},
		"aws secret slash":      {"aws_secret_access_key = /" + aws[1:], aws[1:]},
		"aws pair in csv":       {"AKIA" + made(6, caps, 16) + "," + aws, aws},
		"rsa key":               {"k:\n" + key + "\nok", keyBody},
		"ssh key":               {ssh, sshBody},
		"pgp key":               {pgp, pgpBody},
		"key cut off":           {key[:400], keyBody},
		"key on one line":       {strings.ReplaceAll(key, "\n", `\n`), keyBody[:64]},
		"named":                 {"api_key: " + pw, pw},
		"named bold":            {"*Password:* `" + pw + "`", pw},
		"named json":            {`{"clientSecret": "` + pw + `"}`, pw},
		"named env":             {"STRIPE_KEY=" + pw, pw},
		"named header":          {"X-Api-Key: " + pw, pw},
		"named flag":            {"tool --token " + pw + " run", pw},
		"named cookie":          {"cookie=" + pw, pw},
		"curl long user":        {"curl --user me:" + pw + " https://x", pw},
		"curl user plus":        {"`curl -u bob+ci@example.com:" + pw + "`", pw},
		"curl user percent":     {"curl -u bob%40x.io:" + pw + " https://x", pw},
		"curl user variable":    {"curl -u $USER:" + pw + " https://x", pw},
		"curl user phone":       {"curl -u +bob:" + pw + " x", pw},
		"curl user phone 2":     {"curl -u '+15551234567:" + pw + "' x", pw},
		"curl user empty":       {"curl -u :" + pw + " x", pw},
		"curl user half quoted": {`curl -u "$USER":` + pw + " x", pw},
		"curl user both quoted": {`curl -u "$USER":"` + pw + `" x`, pw},
		"curl user spaced":      {`curl -u "Bob Smith:` + pw + `" x`, pw},
		"curl user short flags": {"curl -sSu bob:" + pw + " x", pw},
		"curl user tab":         {"curl\t-u\tbob:" + pw + "\tx", pw},
		"curl user digits":      {`curl -u "12345:` + pw + `" x; curl -u 12345:` + pw + ` x`, pw},
		"curl user digits 2":    {`-u '12345:` + pw + `' -u12345:` + pw + ` --user "12345:` + pw + `"`, pw},
		"one dash user":         {"x -user admin:" + pw, pw},
		"curl user long name":   {"curl -u " + strings.Repeat("a.", 200) + ":" + pw + " x", pw},
		"curl user next line":   {"curl https://x \\\n  -sSu bob:" + pw + " \\\n -u \\\n bob:" + pw + " -u \\\r\n bob:" + pw, pw},
		"curl by other names":   {"curl.exe -sSu bob:" + pw + "\n$CURL -sSu bob:" + pw + "\ncurl\t-sSu bob:" + pw, pw},
		"curl user glued":       {`curl -sSubob:` + pw + ` -sSUbob:` + pw + ` -Ubob:` + pw + ` -ubob:` + pw, pw},
		"curl list":             {`["curl","-sSu","bob:` + pw + `"] ["curl","-ubob:` + pw + `"] ["curl","-Ubob:` + pw + `"] ["curl","-sSubob:` + pw + `"]`, pw},
		"curl list on lines":    {"[\n \"curl\",\n \"-sSu\",\n \"bob:" + pw + "\"\n]", pw},
		"curl user quote ends":  {`curl -u "bob:"'` + pw + `' -u 'bob:'` + pw + ` -u $'bob:` + pw + `' '-u' 'bob:` + pw + `'`, pw},
		"curl user odd names":   {`curl -u "o'brien:` + pw + `" -u Bob\ Smith:` + pw + ` --proxy-u bob:` + pw, pw},
		"user flags":            {"x --username=bob:" + pw + " --userpwd=bob:" + pw + " --userpass=bob:" + pw + " --user:bob:" + pw, pw},
		"user flags opened":     {"`--user-creds=bob:" + pw + "` (--user-id=bob:" + pw + ")", pw},
		"escaped return":        {`password: \r` + pw + ` \r--username=bob:` + pw, pw},
		"curl user first":       {"-u bob:" + pw, pw},
		"curl user code":        {"`-u bob:" + pw + "`, (-u bob:" + pw + ")", pw},
		"curl user list":        {`["curl", "-u", "bob:` + pw + `"]`, pw},
		"curl long user list":   {`["--user","bob:` + pw + `"]`, pw},
		"curl long user opened": {"[--user bob:" + pw + "], {--user bob:" + pw + "}, x;--user bob:" + pw, pw},
		"curl proxy user":       {"curl --proxy-user bob:" + pw + " x", pw},
		"curl proxy user short": {"curl -U bob:" + pw + " x", pw},
		"curl user quoted":      {"(--user bob:" + pw + ")", pw},
		"curl user":             {"curl -u me:" + pw + " https://x", pw},
		"password bracket":      {"password: Abc9(x7Kq2", "Abc9(x7Kq2"},
		"short password":        {"wifi password: 48291374", "48291374"},
	}
	for name, c := range cases {
		// The same in a document kept as text, as Slack and PHP write one:
		// \/ for /, \uXXXX past ASCII, on its own, after a line, and twice.
		for i, before := range []string{"", "≥ line one:\n", "\ta "} {
			in := raw(map[string]any{"ok": true, "messages": []any{map[string]string{"text": before + c.in + "\nnext"}}})
			for _, in := range []string{in, "note first\n" + in, raw(in)} {
				got := Text(in, "[masked]")
				if at := strings.IndexAny(got, "{\""); !json.Valid([]byte(got[at:])) {
					t.Errorf("%s, %d: broke the JSON: %.300s", name, i, got)
				}
				if leaks(strings.ReplaceAll(got, `\/`, "/"), c.tok) || len(c.tok) < 12 && strings.Contains(got, c.tok) {
					t.Errorf("%s, %d: %.300s", name, i, got)
				}
			}
			doc, _ := json.Marshal(map[string]string{"text": in})
			if got := string(JSON(doc, "[masked]")); !json.Valid([]byte(got)) || leaks(strings.ReplaceAll(got, `\/`, "/"), c.tok) {
				t.Errorf("%s, %d in JSON: %.300s", name, i, got)
			}
		}
	}
	for name, c := range cases {
		got := Text(c.in, "<masked>")
		left := c.tok
		if len(left) < 12 {
			if strings.Contains(got, left) {
				t.Errorf("%s: %q", name, got)
			}
		} else if leaks(got, left) {
			t.Errorf("%s: %q", name, got)
		}
		if !strings.Contains(got, "<masked>") {
			t.Errorf("%s: no mask in %q", name, got)
		}
	}
	for in, want := range map[string]string{
		"Basic " + basic + " and more":                                             "Basic <masked> and more",
		"A=" + an + "\nOTHER_VARIABLE_NAME=x\nB=" + sl + "\nLONG_VARIABLE_NAME2=y": "A=<masked>\nOTHER_VARIABLE_NAME=x\nB=<masked>\nLONG_VARIABLE_NAME2=y",
		"password: hunter22, then go":                                              "password: <masked>, then go",
		"postgres://u:hunter22@db/app live":                                        "postgres://u:<masked>@db/app live",
		"a " + gh + " b " + gh + " c":                                              "a <masked> b <masked> c",
		"x " + gh[:20] + "\n" + gh[20:] + "\nnext line":                            "x <masked>\nnext line",
	} {
		if got := Text(in, "<masked>"); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

// A link keeps the fields after its token.
func TestLinkKeepsItsOtherFields(t *testing.T) {
	const link = "https://x.dev/confirm?token=%s&source=email"
	if got, want := Text(fmt.Sprintf(link, "Zq"+made(30, alnum, 16)), "<masked>"), fmt.Sprintf(link, "<masked>"); got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// Forms a review of this package got past it.
func TestHiddenForms(t *testing.T) {
	gh, pw := "ghp_"+made(1, alnum, 36), "Zq"+made(30, alnum, 16)
	basic, ant := enc("x-access-token:"+gh), "sk-ant-api03-"+made(20, b64[:62], 95)
	low := "a3" + made(32, alnum[26:], 14) + "9z"
	camel := strings.NewReplacer("7", "x").Replace(made(79, alnum[:52], 32)) // no digit
	_, body := pem("PRIVATE KEY")
	for _, c := range []struct{ in, tok string }{
		{"DOCKER_CONFIG_JSON_B64=" + basic, basic},
		{"SERVICE_ACCOUNT_JSON_B64=" + enc("-----BEGIN PRIVATE KEY-----\n"+body), enc("-----BEGIN PRIVATE KEY-----\n" + body)[40:]},
		{"https://x.dev/cb/" + basic, basic},
		{"\x1b[32m" + ant, ant}, {"\x1b[01;31m\x1b[K" + ant, ant}, {`\u001b[32m` + ant, ant}, {`a\u003d` + ant, ant},
		{gh[:9] + "\x1b[0m" + gh[9:], gh}, {gh[:9] + "\u200e" + gh[9:], gh}, {gh[:9] + "\u2062" + gh[9:], gh},
		{"«sk»" + ant[2:], ant}, {"«password»=" + pw, pw}, {"Authorization: «Basic» " + basic, basic},
		{`password="!` + pw + `"`, pw}, {`password="$` + pw + `"`, pw}, {`password: '@` + pw + `'`, pw}, {`password="ab,` + pw + `"`, pw},
		{"password=" + pw + ";x" + pw, pw}, {"password: $" + pw, pw},
		{"aws_secret_access_key=" + made(6, b64[:62], 40) + "=AKIA" + made(6, caps, 16), made(6, b64[:62], 40)},
		{"API_KEY=" + made(31, hexa, 32) + "=OTHER=1", made(31, hexa, 32)}, {"client_secret=" + pw + "=x y", pw},
		{"secret=" + made(78, caps, 20) + "=" + gh, made(78, caps, 20)}, {"token: " + pw[:12] + "=on", pw[:12]}, {"token=" + camel + ":OTHER_KEY=on", camel},
		{"x --token " + pw + ";next", pw}, {"x --token " + pw + "|next", pw}, {"x --api-key " + pw + "," + gh, pw}, {"x --password " + pw + ">out", pw},
		{"client_secret=" + pw + "&grant_type=code2", pw}, {"token=" + low + "&a=b&c=d", low},
		{"client_secret=" + pw + "&K2mN4pQ7rS=", pw}, {"client_secret=" + pw + "&K2mN4pQ7rS=", "K2mN4pQ7rS"}, {"API_KEY=aB3dE6g&" + pw + "=", pw},
		{"{API_KEY=aB3dE6g&" + pw + "=}", pw}, {"API_KEY==aB3dE6g&" + pw + "=", pw}, {"API_KEY=019f3a7c-5d18-7c42-8b6e-2f90d1c4a7e3=on", "019f3a7c-5d18-7c42-8b6e"},
		{"Cookie: a=b; session=" + pw + "; theme=dark", pw}, {"curl -H 'Cookie: sid=" + made(31, hexa, 64) + "; x=1'", made(31, hexa, 64)},
		{"Set-Cookie: connect.sid=" + pw + "; Path=/", pw},
		{"https://" + pw + "@github.com/a/b", pw}, {"https://" + pw + ":x-oauth-basic@github.com/a/b", pw},
		{"eyJ" + made(51, alnum, 3000) + ".eyJ" + made(52, alnum, 80) + "." + made(53, alnum, 40), made(52, alnum, 80)},
		{`{"name":"DB_PASSWORD","value":"` + pw + `"}`, pw}, {`{\"name\": \"DB_PASSWORD\", \"value\": \"` + pw + `\"}`, pw},
		{"password:\n  " + pw + "\nnext", pw}, {"<password>" + pw + "</password>", pw}, {"sshpass -p " + pw + " ssh x", pw},
		{"https://discord.com/api/webhooks/123456789/" + made(54, alnum, 68), made(54, alnum, 68)},
		{"USER: bob PASS: " + pw, pw}, {"password: $" + low, low}, {`password: "!` + low + `"`, low}, {"password: @" + low, low},
		{`\u00absk\u00bb` + ant[2:], ant}, {ant[:9] + `\u200b` + ant[9:], ant},
		{"- name: DB_PASSWORD\n  value: " + pw, pw}, {`os.environ["DB_PASSWORD"] = "` + pw + `"`, pw}, {`"X-Api-Key": ["` + pw + `"]`, pw},
		{"curl -s -b 'a=b; session=" + pw + "' https://x", pw}, {"machine x.dev login bob password " + pw, pw}, {"mysql -h db -u root -p" + pw + " app", pw}, {"mysql -u root -p'" + pw + "' app", pw},
		{"mysql::server::root_password: '" + pw + "'", pw}, {":password: " + pw, pw}, {"{password: " + pw + "}", pw},
		{"redis-cli -h x -a " + pw + " ping", pw},
	} {
		if got := Text(c.in, "<masked>"); leaks(got, c.tok) || !strings.Contains(got, "<masked>") {
			t.Errorf("%.120q: %.200q", c.in, got)
		}
	}
	if got := Text("password: brave42-tiger-lamp", "<masked>"); got != "password: <masked>" {
		t.Error(got)
	}
	for _, v := range []string{"$" + low, "!" + low, "(" + low, pw + ".", pw + ")", pw + "*", "$" + pw, "!" + pw, pw[:8] + ";" + pw[8:], pw[:8] + "'" + pw[8:], pw[:8] + " " + pw[8:]} {
		if got := Value("password", v, "<masked>"); got != "<masked>" {
			t.Errorf("Value(%q) = %q", v, got)
		}
		raw, _ := json.Marshal(map[string]string{"password": v})
		if got := JSON(raw, "<masked>"); leaks(string(got), pw) || leaks(string(got), low) {
			t.Errorf("%s", got)
		}
	}
	for _, in := range []string{
		`{"title":"login with password fails","id":12}`, `[{"title":"login via password broken","n":1},{"title":"next one"}]`,
		`{"password":12345678}`, `{"stats":{"pass":1234}}`, `{"summary":{"pass":0.9512,"fail":0.0488}}`, `{"pass": 123456, "x":[{"pass":1234567}]}`,
		`{"Send Credentials":"\u8cc7\u683c\u60c5\u5831","secret":"\u3299\ufe0f","token":"\u003ctoken>"}`, `{"env":"A_CLIENT_SECRET=\nB2_VERSION_NAME3=x"}`,
	} {
		if got := Text(in, "<masked>"); got != in {
			t.Errorf("changed %s: %s", in, got)
		}
		if got := string(JSON([]byte(in), "<masked>")); got != in {
			t.Errorf("JSON changed %s: %s", in, got)
		}
	}
	if got := Text(`{"text":"machine h login me password `+pw+`"}`, "<masked>"); got != `{"text":"machine h login me password <masked>"}` {
		t.Error(got)
	}
	for _, in := range []string{
		`{"secrets":["` + pw + `","` + pw + `x"],"n":1}`, `[{"name":"DB_PASSWORD","value":"` + pw + `"}]`,
		`{"a":"cut ` + gh, "{\"a\":\"raw\nline " + gh + "\"}", `{"a":"bad \q ` + gh + `"}`, `{"cookie":"sid=` + pw + `; a=b"}`,
	} {
		if got := string(JSON([]byte(in), "<masked>")); leaks(got, gh) || leaks(got, pw) {
			t.Errorf("%s: %s", in, got)
		}
	}
	if got := JSON([]byte(`{"secrets":["a"],"next":"`+pw+`"}`), "<masked>"); !strings.Contains(string(got), pw) {
		t.Errorf("an array's name outlives it: %s", got)
	}
}

// What people and agents need to read stays, byte for byte.
func TestStays(t *testing.T) {
	png := "iVBORw0KGgoAAAANSUhEUgAA" + made(40, b64, 4000)
	for _, s := range []string{
		"merged 5bde0172, was " + made(41, hexa, 40) + " and sha256:" + made(42, hexa, 64),
		"task-019f3a7c-5d18-7c42-8b6e-2f90d1c4a7e3 in session 019f4b2e-91c6-7a05-a3d7-60e8b5f21c94",
		"<@U0EX4MP7UQ3> in <#C0EX4MP1E98|team-rfr> at 1700000000.123456",
		"https://acme.slack.com/archives/D0EX4MP1E97/p1700000000123456?thread_ts=1700000000.123456&cid=D0EX4MP1E97",
		"https://github.com/acme/widgets/pull/1234/files#diff-" + made(43, hexa, 64),
		"https://app.example.com/x?id=42&tab=Usage2&utm_source=slack2024 and https://x.dev:8080/a?email=a@b.co",
		"http://localhost:3000?email=foo@bar.com",
		"data:image/png;base64," + png,
		`{"type":"image","data":"` + png + `"}`,
		"tokens: 1200000, max_tokens: 4096, cache_read_tokens=1834012, token_count: 88123a1",
		"password: required. token: see the thread. secret: none, api_key: null",
		"password is reset; the token expired; HTTP Basic authentication, a Bearer token-based flow",
		"Authorization: Basic authentication is not supported",
		"Authorization: AWS4-HMAC-SHA256 Credential=x",
		"GITHUB_TOKEN=$GITHUB_TOKEN TOKEN2=${SECRETS_V2} token={{ .Token2 }} key=<API_KEY_V2>",
		"token = os.environ['TOKEN2'] ; apiKey: process.env.API_KEY2, secret := cfg.DBPass1",
		"const token = getToken2(user); password = get_pw1(); token = sign2(ctx, user)",
		"`/login?code=${encodeURI(c.code2)}`",
		"accessToken: AccessTokenProvider",
		"password:r.Password9}))(x) token := strings.TrimPrefix9(u[1].Path) pass = req.Body9!.value token: `iso-${id9}`",
		"# Keeps the token: EnricoOwner/publish-unit-results",
		"postgres://postgres:postgres@localhost:5432/app postgres://${USER1}:${PASS1}@db/x https://u:****@h.io/",
		"sort_key=created_at_2 cache_key: user42profile primary_key=id1234567 token_url: https://a/b2",
		"https://u:%3Csaved%3E@x.dev/a?sig=%3Csaved%3E&access_token=%3CTOKEN2%3E",
		"docker build --secret id=npmrc2,src=.npmrc2 . --password-stdin registry1.example.com",
		`printf 'Cookie: __Host-acme_fleet_session=%s\n' "$(cat f)"`, "https://x.dev/confirm?token=%3Csaved%3E&source=email2",
		"x --token $TOKEN2;next --api-key=$(get key2)|y --secret name2,other --secret type=file2,src=/a api_key: LONG_SETTING_NAME_2=on",
		"arn:aws:iam::210987654321:role/app-dev2 210987654321.dkr.ecr.us-west-2.amazonaws.com/x:v12",
		"claude-opus-4-1-20250805 gpt-5.2-codex sk-learn 1.4.2 task-force-2024-planning-session",
		"the regex gh[pousr]_ and the prefix ghp_ and github_pat_ or xoxb- or AKIA or sk-ant-",
		"key: value2024, the key: 12345678, monkey: business99x",
		"~/projects/acme-one/widget/request-router-go/internal/queue/settings/settings.go:417",
		"-----BEGIN PRIVATE KEY----- is how a key starts",

		`docker run --user 1000:1000abcd12 x`, `{"a":["git","push","-u","origin"],"sha":"abc12345x"}`, `{"a":"-u x","b":"Zq7abc12"}`, "date -u +T%H:%M:%S9abc", `docker run -u "$(id -u)":"$(id -g)" x`, `git commit -u "fix the bug: abc12345 is gone"`,
		"menu bob:abc12345x, tar -xu bob:abc12345x, -webkit-user-select:abc12345x",
		"docker run -u $(id -u):$(id -g) x; date -u +%Y%m%d-%H:%M:%S2",
		"a{-webkit-user-select:none;-moz-user-select:a1b2c3d4e5}",
		"-----BEGIN PUBLIC KEY-----\n" + made(44, b64, 64) + "\n-----END PUBLIC KEY-----",
		enc("just a long note about nothing in particular, written twice over"),
		"2026-05-01T10:23:45.678912345Z took 1m2.5s, 12076kB",
		"日本語のメッセージ、鍵ではない: 値",
		"--- PASS: TestSearchV2/retry_3-of-5 (0.01s)\n    --- PASS: step2-verify (0s)\n--- PASS: TestSearchV2 (0.01s)\n--- PASS: TestCredentialsAreMaskedInRows (0.10s)\npass: TestSearchV2",
		"token: internal/auth/token2.go:44 ?key=ENG-1234567 https://x.dev/cb?code=ERR_TIMEOUT_504&key=019f3a7c-5d18-7c42-8b6e-2f90d1c4a7e3",
		"auth: oauth2-proxy, docker run -u 1000:1000abcd12, auth=019f3a7c-5d18-7c42-8b6e-2f90d1c4a7e3 secret: ACME_API_KEY2",
		"\x1b[32mok\x1b[0m «staging» alpha7 took 2s, <token>none</token>, git clone https://github.com/a/b2@v2",
		"password:\n  secretName: db2 password=\"must be 8 characters\" password: !Ref DbSecret2Arn",
		"Cookie: theme=dark; lang=en; ab_test=variant2b", "use sshpass -p with care, mysql -port and redis-cli -a flag, docker run --name mysql -p127.0.0.1:3306:3306 x, login and password reset2 flow",
		"password: $db_pass2 password: @config/pass1.txt pass=!cfg.opts2.pw1 args[token2] = parse(x)",
		"eval pass: ≥95% of runs, pass: 95/100, pass: 99.51%, pass: 10:30:05", ":fortune_cookie: #s-1234567 :old_key: abc12345",
	} {
		if got := Text(s, "<masked>"); got != s {
			t.Errorf("changed:\n%.300q\n%.300q", s, got)
		}
		if in := raw(map[string]string{"text": "a\n" + s}); Text(in, "<masked>") != in {
			t.Errorf("changed in JSON:\n%.300q\n%.300q", in, Text(in, "<masked>"))
		}
	}
}

func TestJSON(t *testing.T) {
	gh, pw := "ghp_"+made(1, alnum, 36), made(30, alnum, 16)
	if got := string(JSON([]byte(`{"text":"{\"token\": \"`+gh+`\"}"}`), "<masked>")); got != `{"text":"{\"token\": \"<masked>\"}"}` {
		t.Error(got)
	}
	inner, _ := json.Marshal(map[string]string{"cmd": "curl -H \"Authorization: Bearer " + pw + "\""})
	doc := map[string]any{
		"n": 12345678901234567, "sha": made(41, hexa, 40), "text": "a <b> & " + gh, "nested": string(inner),
		"args": map[string]any{"password": pw, "list": []string{"x", gh}, "token": nil}, gh: 1,
	}
	raw, _ := json.Marshal(doc)
	got := JSON(raw, "<masked>")
	if !json.Valid(got) || leaks(string(got), gh) || leaks(string(got), pw) {
		t.Fatalf("%s", got)
	}
	if !strings.Contains(string(got), `"n":12345678901234567`) || !strings.Contains(string(got), made(41, hexa, 40)) {
		t.Fatalf("changed what is no secret: %s", got)
	}
	args := `{"args":["-sS","-u","bob:` + pw + `","--password","` + pw + `","-n","bob:abc12345x"],"b":["/usr/bin/curl","-sSu","bob:` + pw + `","-ubob:` + pw + `","-Ubob:` + pw + `","-sSubob:` + pw + `","--user","Bob Smith:` + pw + `","-u","12345:` + pw + `"],"c":["ssh","-Lubob:abc12345x"]}`
	if got, want := string(JSON([]byte(args), "<masked>")), strings.ReplaceAll(args, pw, "<masked>"); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	plain := []byte(`{ "a" : "x\u003cy", "n":1.0 }` + "\n" + `{"b":"\"q\\"}`)
	if got := JSON(plain, "<masked>"); string(got) != string(plain) {
		t.Fatalf("%s", got)
	}
}

// A search shows a few words around a match: a piece of a token there no
// longer looks like one.
func TestSnippet(t *testing.T) {
	gh := "github_pat_" + made(4, alnum, 22) + "_" + made(5, alnum, 59)
	full := "deploy with " + gh + " from the runner box, then remove it"
	for _, s := range []string{
		"…" + gh[34:] + " from the «runner» box…",
		"deploy with «github»_pat_" + gh[11:],
		"…pat_«" + gh[11:33] + "»_" + gh[34:] + " from…",
	} {
		if got := Snippet(s, full, "<masked>", false); leaks(got, gh) || !strings.Contains(got, "<masked>") {
			t.Errorf("%q: %q", s, got)
		}
	}
	if got, want := Snippet("…from the «runner» box…", full, "<masked>", false), "…from the «runner» box…"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := Snippet("…"+gh[34:]+" from the «runner» box…", full, "<masked>", false), "…<masked> from the «runner» box…"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// A window cut inside the token: only its tail is there at all.
	cut := gh[40:] + " from the runner box"
	if got, want := Snippet(gh[40:]+" from the «runner» box", cut, "<masked>", true), "<masked> from the «runner» box"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got, want := Snippet("…tests «pass» here…", "all tests pass here now", "<masked>", true), "…tests «pass» here…"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// No text takes long: 60 KB dense with what each pattern starts on.
func TestLinear(t *testing.T) {
	for _, unit := range []string{"a:", "a=", "token:a:", "a-", "a.a.", "x=y=", `\"k\":`, "%41", "ghp_a", "sk-ant-a-", "xoxb-", "xoxb-1",
		"AKIA ", "://a:", "-----BEGIN PRIVATE KEY-----", "-----BEGIN PRIVATE KEY----- Comment: a a a ", "-----BEGIN PRIVATE KEY-----Version: 1 ", "-----BEGIN PRIVATE KEY-----Hash: a-", "-----BEGIN PRIVATE KEY-----\nHash: a\n", "Comment: a ", "basic a ", "--token ", "aGVsbG8gd29ybGQg", made(50, b64, 64) + "\n", "word ", "'+'", "\n", "eyJ", "-u a:", "(-u=a:", ",-u=a:", "{-u=a:{", "|--user=a:", "(-u=", "\"-u\",", "curl -sSu ", "-u \"a ", "--proxy-u", "-sSu", "\x1b[0m", "«", "a/", "password=\"", "cookie: a=", "cookie=", "cookie:a=", "password=a;b", "?key=", `{"password":1`, `\n` + made(50, b64, 76), "a <b> token: " + made(55, alnum, 20) + " ", "curl -b ", "mysql -p", "login a password ", "name: a\nvalue:", "Cookie: a1=b2;", `{"a":[`, `"a",`, "<a>", "password:\n", "eyJ.", `\\/`, `\\\\\\\\`, `password:\\n`, `\\u2265`} {
		text := strings.Repeat(unit, 60_000/len(unit))
		for name, f := range map[string]func(){
			"Text":           func() { Text(text, "<masked>") },
			"Value cookie":   func() { Value("cookie", text, "<masked>") },
			"Value password": func() { Value("password", text, "<masked>") },
			"JSON":           func() { JSON([]byte(`{"a":[`+text), "<masked>") },
			"Snippet":        func() { Snippet("…word «a» b…", text, "<masked>", true) },
			"Cut":            func() { Cut(text, 1, len(text)-1, "<masked>", true) },
		} {
			took := time.Hour
			for try := 0; try < 3 && took > 6*time.Second; try++ { // a busy box is slow once, a bad pattern every time
				start := time.Now()
				f()
				took = min(took, time.Since(start))
			}
			if took > 6*time.Second {
				t.Errorf("%s of 60 KB of %q took %v", name, unit, took)
			} else if took > time.Second {
				t.Logf("%s %q %v", name, unit, took)
			}
		}
	}
}

// A key cut before its END, with the header lines an encrypted or a PGP one
// has before its body, shows none of the body.
func TestCutKeyWithHeaders(t *testing.T) {
	line := strings.Repeat("Zq7Xk2VbR4", 7)[:64]
	for _, nl := range []string{"\n", "\r\n", `\n`, " "} {
		for _, head := range []string{
			"RSA PRIVATE KEY-----" + nl + "Proc-Type: 4,ENCRYPTED" + nl + "DEK-Info: AES-128-CBC,0123456789ABCDEF0123456789ABCDEF" + nl + nl,
			"PGP PRIVATE KEY BLOCK-----" + nl + "Version: GnuPG v2" + nl + nl,
			"PGP PRIVATE KEY BLOCK-----" + nl + "Version: GnuPG v2" + nl + "Comment:" + nl + nl,
			"PGP PRIVATE KEY BLOCK-----" + nl + `Comment: made on HOST\user --- a-` + nl + nl,
			"PGP PRIVATE KEY BLOCK-----" + nl + nl,
		} {
			for _, body := range []string{line, line + nl + line + nl + line[:7]} {
				if got := Text("key: -----BEGIN "+head+body, "***"); strings.Contains(got, line[:8]) || !strings.HasPrefix(got, "key: -----BEGIN") {
					t.Errorf("%q", got)
				}
			}
		}
	}
	next := "-----BEGIN RSA PRIVATE KEY----- Proc-Type: 4,ENCRYPTED -----BEGIN RSA PRIVATE KEY----- " + line[:22] + " " + line
	if got := Text(next, "***"); strings.Contains(got, line[:8]) {
		t.Errorf("a header read over the next key: %q", got)
	}
	for _, prose := range []string{
		"Note: this is how a key starts",
		"Status: failed\ninternal/server/handlers/upload.go:12: bad header",
		"Name: api\nserviceAccountName: runner",
		"Host: example.com\n\nplease include these headers everywhere",
	} {
		if prose = "-----BEGIN PRIVATE KEY-----\n" + prose; Text(prose, "***") != prose {
			t.Errorf("prose changed: %q", Text(prose, "***"))
		}
	}
}

// Every cut of a text shows no part of a credential that Text no longer finds
// in the piece, and leaves one it still finds as written.
func TestCut(t *testing.T) {
	gh, aws := "ghp_"+made(51, alnum, 36), made(52, alnum, 38)+"a7"
	pw, line := made(55, alnum, 24), made(56, b64, 64)+"\n"
	for _, c := range []struct{ text, secret string }{
		// A neighbour's evidence goes with what is hidden.
		{"x -----BEGIN PRIVATE KEY-----\n" + line + line + line + "password: " + pw + " ok", pw},
		{"x -----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\n\n" + line + line + line + "password: " + pw + " ok", pw},
		{"x aws_token: prod-" + "AK" + "IAZQ3DRSTUVWXY2345 " + aws + " ok", aws},
		{"push with " + gh + " now", gh},
		{"push with " + gh[:20] + "\n    " + gh[20:] + " now", gh},
		{"id " + "AK" + "IAZQ3DRSTUVWXY2345 " + aws + " in the console", aws},
		{"DB_PASSWORD=" + made(53, alnum, 24) + " and more", made(53, alnum, 24)},
		{"# app\npassword:\n" + made(54, alnum, 24) + "\nuser: app", made(54, alnum, 24)},
	} {
		whole := Text(c.text, "***")
		for i := 0; i <= len(c.text); i++ {
			for _, piece := range []string{Cut(c.text, 0, i, "***", false), Cut(c.text, i, len(c.text), "***", false)} {
				if got := Text(piece, "***"); leaks(got, c.secret) {
					t.Errorf("cut at %d of %q: %q", i, whole, got)
				}
			}
		}
		if got := Cut(c.text, 1, len(c.text)-1, "***", false); got != c.text[1:len(c.text)-1] {
			t.Errorf("a whole credential changed: %q", got)
		}
	}
}
