package secretscan

import (
	_ "embed"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

//go:embed bip39_english.txt
var bip39Text string

var bip39 = func() map[string]struct{} {
	m := make(map[string]struct{}, 2048)
	for _, w := range strings.Fields(bip39Text) {
		m[w] = struct{}{}
	}
	return m
}()

// ---------------------------------------------------------------------------
// Strict families: formats that are secrets wherever they appear.

type prefixRule struct {
	re   *regexp.Regexp
	kind string
	// boundary decides which preceding byte disqualifies a match
	// (Go regexp has no lookbehind).
	boundary func(prev byte) bool
}

func notAlnum(b byte) bool { return !isASCIIAlnum(b) }
func notDigit(b byte) bool { return b < '0' || b > '9' }
func anyByte(byte) bool    { return true }

var prefixRules = func() []prefixRule {
	r := func(p, kind string, boundary func(byte) bool) prefixRule {
		return prefixRule{regexp.MustCompile(p), kind, boundary}
	}
	return []prefixRule{
		r(`gh[pousr]_[A-Za-z0-9]{36,}`, KindToken, notAlnum),
		r(`github_pat_[A-Za-z0-9_]{60,}`, KindToken, notAlnum),
		r(`glpat-[A-Za-z0-9_\-]{20,}`, KindToken, notAlnum),
		r(`sk-ant-[A-Za-z0-9_\-]{20,}`, KindAPIKey, notAlnum),
		r(`sk-(?:proj-|svcacct-|or-v1-)?[A-Za-z0-9_\-]{20,}`, KindAPIKey, notAlnum),
		r(`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`, KindAPIKey, notAlnum),
		r(`whsec_[A-Za-z0-9]{20,}`, KindAPIKey, notAlnum),
		r(`xox[abposr]-[A-Za-z0-9\-]{10,}`, KindToken, notAlnum),
		r(`xapp-\d-[A-Za-z0-9\-]{20,}`, KindToken, notAlnum),
		r(`AIza[A-Za-z0-9_\-]{35}`, KindAPIKey, notAlnum),
		r(`(?:AKIA|ASIA)[A-Z2-7]{16}`, KindAPIKey, notAlnum),
		r(`GOCSPX-[A-Za-z0-9_\-]{20,}`, KindAPIKey, notAlnum),
		r(`ya29\.[A-Za-z0-9_\-]{30,}`, KindToken, notAlnum),
		r(`hf_[A-Za-z0-9]{30,}`, KindToken, notAlnum),
		r(`SG\.[A-Za-z0-9_\-]{16,}\.[A-Za-z0-9_\-]{30,}`, KindAPIKey, notAlnum),
		// Telegram bot tokens also appear inside URLs as ".../bot<token>/...".
		r(`\d{8,10}:AA[A-Za-z0-9_\-]{30,}`, KindToken, notDigit),
		r(`npm_[A-Za-z0-9]{36}`, KindToken, notAlnum),
		r(`dckr_pat_[A-Za-z0-9_\-]{20,}`, KindToken, notAlnum),
		r(`pypi-AgE[A-Za-z0-9_\-]{50,}`, KindToken, notAlnum),
		r(`shp(?:at|ss|ca|pa)_[a-fA-F0-9]{32}`, KindToken, notAlnum),
		r(`lin_api_[A-Za-z0-9]{40}`, KindAPIKey, notAlnum),
		r(`gsk_[A-Za-z0-9]{48,}`, KindAPIKey, notAlnum),
		r(`AGE-SECRET-KEY-1[A-Z0-9]{58}`, KindPrivateKey, notAlnum),
		r(`SK[0-9a-f]{32}`, KindAPIKey, notAlnum),
		r(`[MN][A-Za-z0-9_\-]{23,27}\.[A-Za-z0-9_\-]{6}\.[A-Za-z0-9_\-]{27,}`, KindToken, notAlnum),
		r(`eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{10,}`, KindToken, notAlnum),
		r(`dop_v1_[a-f0-9]{64}`, KindToken, notAlnum),
		r(`pat[A-Za-z0-9]{14}\.[a-f0-9]{64}`, KindToken, notAlnum),
		// Webhook URLs are bearer credentials in their entirety.
		r(`https://hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9]+/[A-Za-z0-9]+/[A-Za-z0-9]{16,}`, KindToken, anyByte),
		r(`https://(?:ptb\.|canary\.)?discord(?:app)?\.com/api/webhooks/\d{5,}/[A-Za-z0-9_\-]{30,}`, KindToken, anyByte),
	}
}()

var (
	pemRE     = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----[\s\S]+?-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----`)
	urlCredRE = regexp.MustCompile(`[a-z][a-z0-9+.\-]*://[^\s:/@]+:([^\s@/]+)@`)
	authRE    = regexp.MustCompile(`(?i)\b(?:authorization:\s*)?(?:bearer|token|basic)[ \t]+([A-Za-z0-9_\-+/=.~]{16,})`)
	assignRE  = regexp.MustCompile(`(?i)\b([\w.\-]*(?:api[_\-]?key|apikey|token|secret|passw(?:or)?d|passwd|pwd|auth|access[_\-]?key|client[_\-]?secret|private[_\-]?key)[\w.\-]*)["']?[ \t]*(?:=|:)[ \t]*["']?([^\s"',;]{6,})`)
	mysqlPRE  = regexp.MustCompile(`\bmysql(?:dump|admin|sh)?\b[^\n]*?[ \t]-p([^\s'"]{4,})`)
	slashRE   = regexp.MustCompile(`[\w.+\-]+@[\w\-]+\.[\w.]+[ \t]*(?:/|\||:)[ \t]*(\S{4,})`)
	cardRE    = regexp.MustCompile(`(?:\d[ -]?){12,18}\d`)
	urlRE     = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://[^\s"'<>` + "`" + `]+`)
	tokchRE   = regexp.MustCompile(`[A-Za-z0-9_\-+/=.~]{20,}`)
	ibanPreRE = regexp.MustCompile(`(?i)\bil\d\d`)
)

// ---------------------------------------------------------------------------
// Placeholders and look-alikes.

var placeholderRE = regexp.MustCompile(`(?i)^(?:<.*>|\$\{?.*|%.*%|x{3,}|\*{3,}|\.{3,}|changeme|your[_-]?.*|example.*|dummy|redacted|null|none|nil|true|false|undefined|os\.environ.*|os\.getenv.*|process\.env.*|env\(.*|getenv.*|\{\{.*|\[.*\])$`)

var fakeRE = regexp.MustCompile(`(?i)(x{4,}|your|example|placeholder|dummy|changeme|<|>|\*{3,})`)

// isFake reports placeholder-looking values (Python FAKE_RE incl. the
// "(.)\1{7,}" back-reference, which Go regexp cannot express).
func isFake(v string) bool {
	if fakeRE.MatchString(v) {
		return true
	}
	run, prev := 0, rune(-1)
	for _, r := range v {
		if r == prev {
			run++
			if run >= 7 {
				return true
			}
		} else {
			run, prev = 0, r
		}
	}
	return false
}

var stopWords = setOf("the", "is", "a", "an", "to", "for", "and", "pad", "reset", "here", "again", "changed", "change",
	"expired", "email", "arrived", "keeps", "manager", "protected", "required", "policy", "number", "field", "below",
	"same", "it", "my", "your", "our", "this", "that", "not", "none", "n/a", "missing", "sent", "via", "with",
	"in", "on", "of", "from", "bearer", "basic", "token", "new", "old", "card", "door", "office", "at", "page",
	"screen", "form", "review", "base", "name", "words", "phrase", "app", "stdin",
	// password managers and vaults: "password: see 1Password"
	"1password", "lastpass", "bitwarden", "keepass", "keepassxc", "dashlane", "keychain", "vault")

// Words right after a keyword that mean the keyword is not introducing a
// secret ("PIN pad", "password manager", "booking code" in Hebrew, ...).
var negFollow = setOf("pad", "pads", "manager", "managers", "reset", "resets", "policy", "policies", "review",
	"reviews", "base", "snippet", "snippets", "block", "editor", "change", "changed", "expired", "expires",
	"hint", "hints", "strength", "requirements", "rules", "field", "prompt", "protected", "less", "free",
	"booking", "order", "promo", "coupon", "discount", "class", "classroom", "tracking", "reference",
	"course", "courses", "קורס", "הקורס", "שיעור", "כיתה", "הכיתה",
	"הזמנה", "קופון", "הנחה", "מבצע", "קופה", "מעקב", "משלוח", "אישור", "שגיאה")

// Words right before a keyword that make it a non-secret code.
var negPrecede = setOf("zip", "postal", "post", "qr", "promo", "promotional", "error", "source", "country", "area",
	"status", "discount", "coupon", "referral", "invite", "invitation", "class", "tracking", "booking",
	"confirmation", "reservation", "voucher", "bar", "color", "colour", "dress", "morse", "machine", "exit")

var digitHashRE = regexp.MustCompile(`^\d{3,8}#?$`)
var digitSepRE = regexp.MustCompile(`^[*#]?[\d][\d\-. *#]*[\d#]$`)
var versionRE = regexp.MustCompile(`^v?\d+(?:\.\d+)+$`)
var dateTimeRE = regexp.MustCompile(`^\d{1,4}[/.:]\d{1,2}(?:[/.:]\d{1,4})?$`)
var emailRE = regexp.MustCompile(`^[\w.+\-]+@[\w\-]+\.[\w.\-]+$`)
var allLettersRE = regexp.MustCompile(`^[A-Za-z][A-Za-z!@#$%^&*._-]{5,}$`)

func hasDigit(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0
}
func hasASCIILetter(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 128 && unicode.IsLetter(r) }) >= 0
}
func hasLower(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r >= 'a' && r <= 'z' }) >= 0
}
func hasUpper(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r >= 'A' && r <= 'Z' }) >= 0
}
func hasSymbol(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return !(r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r))) }) >= 0
}
func isASCIIAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
func isWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// ---------------------------------------------------------------------------
// Keyword-anchored prose: "<kw> [for x] [is|:|->|=] VALUE".

// kwClass groups keywords by which values they introduce.
type kwClass int

const (
	kwPass    kwClass = iota // passwords: accept short digit strings too
	kwNumeric                // pin/code/combo: digits, spoken digits
	kwCVV                    // card security codes
	kwLogin                  // login/creds: weaker anchor
)

var englishKW = map[string]kwClass{
	"password": kwPass, "passwords": kwPass, "passcode": kwPass, "passphrase": kwPass, "pass": kwPass,
	"pw": kwPass, "pwd": kwPass, "passwd": kwPass,
	"pin": kwNumeric, "code": kwNumeric, "combo": kwNumeric, "combination": kwNumeric, "passkey": kwPass,
	"cvv": kwCVV, "cvc": kwCVV, "cvv2": kwCVV, "cvc2": kwCVV,
	"creds": kwLogin, "login": kwLogin,
}

var hebrewKW = map[string]kwClass{
	"סיסמה": kwPass, "סיסמא": kwPass, "סיסמת": kwPass, "סיסמתי": kwPass,
	"קוד": kwNumeric, "קודן": kwNumeric,
}

// Multi-word keywords (card security codes in particular).
var phraseKW = regexp.MustCompile(`(?i)\bsecurity\s+code\b|\bcard\s+verification\b|ספרות\s+(?:בגב|מאחור|אחוריות)|קוד\s+(?:האבטחה|אבטחה)`)

var hebrewPrefixes = "והלבשמכ"

func keywordClass(word string) (kwClass, bool) {
	if c, ok := englishKW[strings.ToLower(word)]; ok {
		return c, true
	}
	w := word
	for i := 0; i < 3; i++ {
		if c, ok := hebrewKW[w]; ok {
			return c, true
		}
		r, size := utf8.DecodeRuneInString(w)
		if size == 0 || !strings.ContainsRune(hebrewPrefixes, r) {
			break
		}
		w = w[size:]
	}
	return 0, false
}

var separators = setOf("is", "was", "are", "=", ":", "-", "->", "=>", "–", "—", "היא", "הוא", "זה", "זו")

var numberWords = setOf("zero", "oh", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine",
	"אפס", "אחת", "אחד", "שתיים", "שתים", "שניים", "שנים", "שלוש", "שלושה", "ארבע", "ארבעה", "חמש", "חמישה",
	"שש", "שישה", "שבע", "שבעה", "שמונה", "תשע", "תשעה")

var tokenRE = regexp.MustCompile(`[^\s,;]+`)

type keywordHit struct {
	a, b  int // byte range of the keyword
	class kwClass
	word  string
}

func (d *detector) keywordHits() []keywordHit {
	var hits []keywordHit
	text := d.text
	// Scan Unicode words (Go's \w and \b are ASCII-only).
	i := 0
	prevWord := ""
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !isWordRune(r) {
			i += size
			continue
		}
		j := i
		for j < len(text) {
			r2, s2 := utf8.DecodeRuneInString(text[j:])
			if !isWordRune(r2) {
				break
			}
			j += s2
		}
		word := text[i:j]
		if c, ok := keywordClass(word); ok && !negPrecede[strings.ToLower(prevWord)] && !d.inURL(i) {
			hits = append(hits, keywordHit{i, j, c, strings.ToLower(word)})
		}
		prevWord = word
		i = j
	}
	for _, m := range phraseKW.FindAllStringIndex(text, -1) {
		if !d.inURL(m[0]) {
			hits = append(hits, keywordHit{m[0], m[1], kwCVV, "cvv"})
		}
	}
	return hits
}

// looksPassword ports the Python heuristic with extra look-alike checks.
// It returns the (trimmed) value or "" when tok is not a plausible secret.
func looksPassword(tok string, class kwClass) string {
	v := strings.Trim(tok, ".\"'()[]`{}")
	v = strings.TrimLeft(v, ":=")
	v = strings.TrimRight(v, ".:")
	if utf8.RuneCountInString(v) < 3 || stopWords[strings.ToLower(v)] || placeholderRE.MatchString(v) {
		return ""
	}
	if strings.HasPrefix(v, "-") || strings.Contains(v, "://") || strings.HasPrefix(strings.ToLower(v), "www.") ||
		strings.Contains(v, "(") || emailRE.MatchString(v) || versionRE.MatchString(v) || dateTimeRE.MatchString(v) {
		return ""
	}
	if digitHashRE.MatchString(v) {
		if class == kwLogin {
			return ""
		}
		if class == kwCVV && len(strings.TrimSuffix(v, "#")) > 4 {
			return ""
		}
		return v
	}
	if digitSepRE.MatchString(v) && !hasASCIILetter(v) {
		// "18-04-33", "*4410", "1948#": short numeric codes. Longer digit
		// strings with separators are phone, account and order numbers.
		n := 0
		for _, r := range v {
			if r >= '0' && r <= '9' {
				n++
			}
		}
		if class == kwLogin || class == kwCVV || n < 3 || n > 8 {
			return ""
		}
		return v
	}
	d, a, sym := hasDigit(v), hasASCIILetter(v), hasSymbol(v)
	if class == kwNumeric && !d {
		return ""
	}
	if class == kwCVV {
		return ""
	}
	if (d && a) || (sym && (a || d)) || (a && hasLower(v) && hasUpper(v)) {
		return v
	}
	return ""
}

func (d *detector) keywordRule() {
	text := d.text
	for _, kw := range d.keywordHits() {
		eol := strings.IndexByte(text[kw.b:], '\n')
		if eol < 0 {
			eol = len(text)
		} else {
			eol += kw.b
		}
		limit := kw.b
		for n := 0; limit < eol && n < 70; n++ {
			_, size := utf8.DecodeRuneInString(text[limit:])
			limit += size
		}
		rest := text[kw.b:limit]
		sepSeen := false
		prevEnd := 0
		words := 0
		for ti, tm := range tokenRE.FindAllStringIndex(rest, -1) {
			gap := rest[prevEnd:tm[0]]
			if strings.ContainsAny(gap, ",;") {
				break // clause ended without a value
			}
			prevEnd = tm[1]
			tok := rest[tm[0]:tm[1]]
			low := strings.ToLower(tok)
			if ti == 0 && negFollow[strings.Trim(low, ".:")] {
				break
			}
			if separators[low] {
				sepSeen = true
				continue
			}
			if strings.HasSuffix(tok, ":") && len(tok) > 1 {
				sepSeen = true
				words++
				continue
			}
			if tok == "." {
				break
			}
			start := kw.b + tm[0]
			// Spoken digits: "four eight two one", "שש שתיים אחת אחת".
			if kw.class != kwLogin && numberWords[strings.Trim(low, ".")] {
				if a, b, ok := d.numberRun(start, eol, numberWords); ok {
					d.add(a, b, pinKind(kw.class))
					break
				}
			}
			// Spaced single digits: "2 7 9 1".
			if kw.class == kwNumeric && len(tok) == 1 && tok[0] >= '0' && tok[0] <= '9' {
				if a, b, ok := d.digitRun(start, eol); ok {
					d.add(a, b, KindPIN)
					break
				}
			}
			v := looksPassword(tok, kw.class)
			if v == "" && sepSeen && kw.class != kwLogin && allLettersRE.MatchString(strings.TrimRight(tok, ".")) &&
				!stopWords[low] && hebrewOrColonContext(text[kw.a:start]) {
				v = strings.TrimRight(tok, ".")
			}
			if v != "" {
				a := start + strings.Index(tok, v)
				d.add(a, a+len(v), valueKind(kw.class, v))
				break
			}
			words++
			if words >= 6 || strings.HasSuffix(tok, ".") || strings.HasSuffix(tok, "!") || strings.HasSuffix(tok, "?") {
				break
			}
		}
	}
}

func hebrewOrColonContext(s string) bool {
	if strings.Contains(s, ":") {
		return true
	}
	for _, r := range s {
		if r >= 0x0590 && r <= 0x05ff {
			return true
		}
	}
	return false
}

func pinKind(c kwClass) string {
	if c == kwCVV {
		return KindCard
	}
	if c == kwPass {
		return KindPassword
	}
	return KindPIN
}

func valueKind(c kwClass, v string) string {
	switch {
	case c == kwCVV:
		return KindCard
	case c == kwNumeric && !hasASCIILetter(v):
		return KindPIN
	}
	return KindPassword
}

// numberRun finds >= 4 spoken digits starting at byte start.
func (d *detector) numberRun(start, eol int, words map[string]bool) (int, int, bool) {
	text := d.text[:eol]
	i, end, n := start, start, 0
	for i < len(text) {
		j := i
		for j < len(text) {
			r, size := utf8.DecodeRuneInString(text[j:])
			if !isWordRune(r) {
				break
			}
			j += size
		}
		if j == i || !words[strings.ToLower(text[i:j])] {
			break
		}
		n++
		end = j
		k := j
		for k < len(text) && strings.IndexByte(" \t,-", text[k]) >= 0 {
			k++
		}
		if k == j {
			break
		}
		i = k
	}
	return start, end, n >= 4
}

// digitRun finds >= 4 single digits separated by single spaces.
func (d *detector) digitRun(start, eol int) (int, int, bool) {
	text := d.text[:eol]
	i, end, n := start, start, 0
	for i < len(text) && text[i] >= '0' && text[i] <= '9' {
		if i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9' {
			break
		}
		n++
		end = i + 1
		if i+2 < len(text) && text[i+1] == ' ' {
			i += 2
			continue
		}
		break
	}
	return start, end, n >= 4
}

// ---------------------------------------------------------------------------
// Credential lists: a header line ("pwds", "passwords", "סיסמאות") followed by
// "- label: value" lines.

var listHeaderRE = regexp.MustCompile(`(?i)(?:^|[^\pL\pN_])(?:passwords|pwds|passcodes|logins|credentials|creds|סיסמאות|סיסמות)(?:$|[^\pL\pN_])`)
var listLineRE = regexp.MustCompile(`^[ \t]*(?:[-*•·]|\d{1,2}[.)])?[ \t]*([^:\n]{1,30}?)(?:[ \t]*:[ \t]*|[ \t]{2,}|[ \t]+[-–=][ \t]+)(\S+)[ \t]*$`)

func (d *detector) credentialListRule() {
	text := d.text
	lines := strings.SplitAfter(text, "\n")
	off := 0
	inList := false
	for _, line := range lines {
		lineStart := off
		off += len(line)
		body := strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(body) == "" {
			inList = false
			continue
		}
		if listHeaderRE.MatchString(body) && !listLineRE.MatchString(body) {
			inList = true
			continue
		}
		if !inList {
			continue
		}
		m := listLineRE.FindStringSubmatchIndex(body)
		if m == nil {
			inList = false
			continue
		}
		val := body[m[4]:m[5]]
		if v := looksPassword(val, kwPass); v != "" && !digitHashRE.MatchString(v) {
			a := lineStart + m[4] + strings.Index(val, v)
			d.add(a, a+len(v), KindPassword)
		}
	}
}

// ---------------------------------------------------------------------------
// Login blocks: a user line ("U: me@x.com", "User: amit", "משתמש: …") with
// "P: value" lines right below it, including "Old P:" / "New P:". A bare "P:"
// is too common to trust on its own, so it counts only under a user line.

var loginUserLineRE = regexp.MustCompile(`(?i)^[ \t]*(?:[-*•·][ \t]*)?(?:u|usr|user|user ?name|login|e-?mail|mail|id|שם משתמש|משתמש|מייל)[ \t]*[:=][ \t]*\S`)
var loginPassLineRE = regexp.MustCompile(`(?i)^[ \t]*(?:[-*•·][ \t]*)?(?:(?:old|new|prev|previous|current|ישנה|חדשה)[ \t]+)?(?:p|pw|pwd|pass|password|סיסמה|סיסמא)[ \t]*[:=][ \t]*(\S+)`)

func (d *detector) loginBlockRule() {
	lines := strings.SplitAfter(d.text, "\n")
	off := 0
	sinceUser := -1 // lines since the last user line in this block
	for _, line := range lines {
		lineStart := off
		off += len(line)
		body := strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(body) == "" {
			sinceUser = -1
			continue
		}
		if loginUserLineRE.MatchString(body) && !loginPassLineRE.MatchString(body) {
			sinceUser = 0
			continue
		}
		if sinceUser < 0 {
			continue
		}
		sinceUser++
		if sinceUser > 4 {
			sinceUser = -1
			continue
		}
		m := loginPassLineRE.FindStringSubmatchIndex(body)
		if m == nil {
			continue
		}
		val := body[m[2]:m[3]]
		if v := looksPassword(val, kwPass); v != "" {
			a := lineStart + m[2] + strings.Index(val, v)
			if !d.overlaps(a, a+len(v)) {
				d.add(a, a+len(v), KindPassword)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Backup / recovery codes: a header line followed by lines of short codes.

var backupHeaderRE = regexp.MustCompile(`(?i)(?:backup|recovery|2fa|mfa|one[- ]time|emergency)\s+codes?|קודי\s+(?:גיבוי|שחזור|אימות|חירום)|קודי\s+(?:ה)?גיבוי`)
var backupCodeRE = regexp.MustCompile(`[A-Za-z0-9]{3,6}[ -]?[A-Za-z0-9]{3,6}`)
var backupLineRE = regexp.MustCompile(`^[ \t]*(?:[-*•]|\d{1,2}[.)])?[ \t]*((?:[A-Za-z0-9]{3,6}[ -]?[A-Za-z0-9]{3,6}[ \t,]*){1,4})$`)

func (d *detector) backupCodeRule() {
	text := d.text
	for _, hm := range backupHeaderRE.FindAllStringIndex(text, -1) {
		nl := strings.IndexByte(text[hm[1]:], '\n')
		if nl < 0 {
			continue
		}
		pos := hm[1] + nl + 1
		var found [][2]int
		for pos < len(text) && len(found) < 64 {
			end := strings.IndexByte(text[pos:], '\n')
			if end < 0 {
				end = len(text)
			} else {
				end += pos
			}
			line := strings.TrimRight(text[pos:end], "\r")
			m := backupLineRE.FindStringSubmatchIndex(line)
			if m == nil {
				break
			}
			for _, cm := range backupCodeRE.FindAllStringIndex(line[m[2]:m[3]], -1) {
				code := line[m[2]+cm[0] : m[2]+cm[1]]
				if hasDigit(code) {
					found = append(found, [2]int{pos + m[2] + cm[0], pos + m[2] + cm[1]})
				}
			}
			pos = end + 1
		}
		if len(found) >= 2 {
			for _, f := range found {
				d.add(f[0], f[1], KindBackupCode)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Detector.

type detector struct {
	text  string
	spans []rawSpan
	urls  [][]int
}

func (d *detector) add(a, b int, kind string) {
	if b <= a || a < 0 || b > len(d.text) {
		return
	}
	if isFake(d.text[a:b]) {
		return
	}
	d.spans = append(d.spans, rawSpan{a: a, b: b, kind: kind, source: SourceRules})
}

func (d *detector) inURL(pos int) bool {
	for _, u := range d.urls {
		if u[0] <= pos && pos < u[1] {
			return true
		}
	}
	return false
}

func (d *detector) overlaps(a, b int) bool {
	for _, s := range d.spans {
		if s.a < b && a < s.b {
			return true
		}
	}
	return false
}

func detectRules(text string) []rawSpan {
	d := &detector{text: text, urls: urlRE.FindAllStringIndex(text, -1)}
	// Strict families.
	for _, m := range pemRE.FindAllStringIndex(text, -1) {
		d.add(m[0], m[1], KindPrivateKey)
	}
	for _, pr := range prefixRules {
		for _, m := range pr.re.FindAllStringIndex(text, -1) {
			if m[0] > 0 && !pr.boundary(text[m[0]-1]) {
				continue
			}
			d.add(m[0], m[1], pr.kind)
		}
	}
	for _, m := range urlCredRE.FindAllStringSubmatchIndex(text, -1) {
		v := text[m[2]:m[3]]
		lv := strings.ToLower(v)
		if !placeholderRE.MatchString(v) && lv != "password" && lv != "pass" && lv != "pwd" && lv != "secret" {
			d.add(m[2], m[3], KindConnectionPassword)
		}
	}
	for _, m := range authRE.FindAllStringSubmatchIndex(text, -1) {
		v := text[m[2]:m[3]]
		if hasDigit(v) || (hasLower(v) && hasUpper(v)) {
			d.add(m[2], m[3], KindToken)
		}
	}
	for _, m := range mysqlPRE.FindAllStringSubmatchIndex(text, -1) {
		if v := text[m[2]:m[3]]; !placeholderRE.MatchString(v) {
			d.add(m[2], m[3], KindPassword)
		}
	}
	d.cardRule()
	d.seedRule()
	// Context rules.
	d.assignRule()
	d.keywordRule()
	d.credentialListRule()
	d.loginBlockRule()
	d.slashRule()
	d.backupCodeRule()
	d.entropyRule()
	return d.spans
}

func (d *detector) assignRule() {
	text := d.text
	for _, m := range assignRE.FindAllStringSubmatchIndex(text, -1) {
		key := strings.ToLower(text[m[2]:m[3]])
		v := strings.TrimRight(text[m[4]:m[5]], ")")
		lv := strings.ToLower(v)
		if placeholderRE.MatchString(v) || stopWords[lv] || isLettersUnderscore(v) || strings.Contains(v, "(") ||
			strings.Contains(v, "://") || strings.HasPrefix(v, "$") || versionRE.MatchString(v) {
			continue
		}
		isPass := strings.Contains(key, "pass") || strings.Contains(key, "pwd") || strings.Contains(key, "pin")
		if !isPass && isDigits(v) {
			continue
		}
		kind := KindAPIKey
		switch {
		case isPass:
			kind = KindPassword
		case strings.Contains(key, "private"):
			kind = KindPrivateKey
		case strings.Contains(key, "token") || strings.Contains(key, "auth"):
			kind = KindToken
		}
		d.add(m[4], m[4]+len(v), kind)
	}
}

func isLettersUnderscore(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func (d *detector) slashRule() {
	for _, m := range slashRE.FindAllStringSubmatchIndex(d.text, -1) {
		if d.inURL(m[0]) {
			continue
		}
		tok := d.text[m[2]:m[3]]
		if v := looksPassword(tok, kwPass); v != "" {
			a := m[2] + strings.Index(tok, v)
			d.add(a, a+len(v), KindPassword)
		}
	}
}

func luhn(digits string) bool {
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		v := int(digits[i] - '0')
		if (len(digits)-1-i)%2 == 1 {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
	}
	return sum%10 == 0
}

func (d *detector) cardRule() {
	text := d.text
	for _, m := range cardRE.FindAllStringIndex(text, -1) {
		a, b := m[0], m[1]
		if a > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:a])
			if isWordRune(r) {
				continue
			}
		}
		if b < len(text) && text[b] >= '0' && text[b] <= '9' {
			continue
		}
		var digits strings.Builder
		for i := a; i < b; i++ {
			if text[i] >= '0' && text[i] <= '9' {
				digits.WriteByte(text[i])
			}
		}
		ds := digits.String()
		pre := strings.ToLower(text[max(0, a-12):a])
		if len(ds) < 13 || len(ds) > 19 || !luhn(ds) || strings.Contains(pre, "iban") || ibanPreRE.MatchString(text[max(0, a-6):a]) {
			continue
		}
		d.add(a, b, KindCard)
	}
}

var lowerWordRE = regexp.MustCompile(`[a-z]+`)
var seedGapRE = regexp.MustCompile(`^[\s,]*(?:\d{1,2}[.):\-]?)?[\s,]*$`)

func (d *detector) seedRule() {
	text := d.text
	words := lowerWordRE.FindAllStringIndex(text, -1)
	var run [][]int
	flush := func() {
		if len(run) >= 12 {
			d.add(run[0][0], run[len(run)-1][1], KindSeedPhrase)
		}
		run = run[:0]
	}
	for _, w := range words {
		_, ok := bip39[text[w[0]:w[1]]]
		// whole word only: "[a-z]+" inside "Wallet" would be "allet".
		if ok && w[0] > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:w[0]])
			if isWordRune(r) && !(r >= '0' && r <= '9') {
				ok = false
			}
		}
		if ok && w[1] < len(text) {
			r, _ := utf8.DecodeRuneInString(text[w[1]:])
			if isWordRune(r) && !(r >= '0' && r <= '9') {
				ok = false
			}
		}
		if ok && (len(run) == 0 || seedGapRE.MatchString(text[run[len(run)-1][1]:w[0]])) {
			run = append(run, w)
			continue
		}
		flush()
		if ok {
			run = append(run, w)
		}
	}
	flush()
}

// ---------------------------------------------------------------------------
// Context-gated high-entropy tokens.

var (
	uuidRE      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hexRE       = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	ctxRE       = regexp.MustCompile(`(?i)(key|token|secret|apikey|api|bearer|password|passwd|credential|creds|webhook|סיסמ|מפתח|טוקן)`)
	notCtxRE    = regexp.MustCompile(`(?i)(sha|md5|checksum|hash|commit|digest|revert|build|request id|req[_-]?id|trace|span|uuid|etag|base64 of|data:image|public key|pubkey|fingerprint|ssh-|ecdsa-|revision|rev |tx |txid|transaction|wallet|address|btc|eth\b)`)
	fileTailRE  = regexp.MustCompile(`[./]\w+\.\w{2,4}$`)
	lookalikeRE = regexp.MustCompile(`^(?:0x[0-9a-fA-F]{40,}|bc1[a-z0-9]{25,}|AC[0-9a-f]{32}|AAAA[A-Za-z0-9+/]{20,}=*)$`)
)

func entropy(s string) float64 {
	counts := map[rune]int{}
	n := 0
	for _, r := range s {
		counts[r]++
		n++
	}
	e := 0.0
	for _, c := range counts {
		p := float64(c) / float64(n)
		e -= p * math.Log2(p)
	}
	return e
}

func maxAlnumRun(s string) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if isASCIIAlnum(s[i]) {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}

func (d *detector) entropyRule() {
	text := d.text
	for _, m := range tokchRE.FindAllStringIndex(text, -1) {
		a, b := m[0], m[1]
		t := strings.Trim(text[a:b], ".=")
		if d.inURL(a) || uuidRE.MatchString(t) || d.overlaps(a, b) || lookalikeRE.MatchString(t) {
			continue
		}
		if strings.HasPrefix(t, "iVBOR") || strings.HasPrefix(t, "data:") {
			continue
		}
		lineStart := strings.LastIndexByte(text[:a], '\n') + 1
		ctx := text[max(lineStart, a-40):a]
		prevLine := ""
		if lineStart > 0 {
			ps := strings.LastIndexByte(text[:lineStart-1], '\n') + 1
			prevLine = text[ps : lineStart-1]
		}
		lowPre := strings.ToLower(text[max(0, a-7):a])
		if notCtxRE.MatchString(ctx) || strings.HasSuffix(lowPre, "sha256:") || strings.HasSuffix(lowPre, "sha1:") || strings.HasSuffix(lowPre, "@") {
			continue
		}
		ctxHit := ctxRE.MatchString(ctx) ||
			(strings.TrimSpace(text[lineStart:a]) == "" && ctxRE.MatchString(prevLine) && !notCtxRE.MatchString(prevLine))
		classes := 0
		if hasLower(t) {
			classes++
		}
		if hasUpper(t) {
			classes++
		}
		if hasDigit(t) {
			classes++
		}
		kind := KindAPIKey
		if strings.Contains(strings.ToLower(ctx+prevLine), "token") || strings.Contains(ctx+prevLine, "טוקן") {
			kind = KindToken
		}
		if hexRE.MatchString(t) {
			if ctxHit && len(t) >= 24 {
				d.add(a, b, kind)
			}
			continue
		}
		run := maxAlnumRun(t)
		if classes == 3 && entropy(t) >= 3.8 && (ctxHit || len(t) >= 24) && !fileTailRE.MatchString(t) &&
			(run >= 16 || ctxHit && run >= 10) {
			d.add(a, b, kind)
		}
	}
}
