package books

import (
	"regexp"
	"strings"
	"unicode"
)

// Titles are built only from words that are in the shared path. The search text is used for one
// thing: telling which of those words are the author. BookOrbit searches for "title author".

var (
	dash       = regexp.MustCompile(`\s+[-–—]\s+`)
	junk       = regexp.MustCompile(`(?i)[(\[]?\b(z-?lib(rary)?(\.\w+)?|libgen(\.\w+)?|www\.\S+)\b[)\]]?`)
	formatTag  = regexp.MustCompile(`(?i)[(\[]\s*\.?(epub|azw3|mobi|pdf|m4b|mp3|m4a|flac)\s*[)\]]`)
	spaces     = regexp.MustCompile(`\s+`)
	trackOnly  = regexp.MustCompile(`(?i)^(track|chapter|ch|part|pt|cd|dis[ck])?\s*\d{1,4}$`)
	leadNumber = regexp.MustCompile(`^\d{1,3}\s*[-.)]\s+`)
	byAuthor   = regexp.MustCompile(`(?i)^(.+?)\s+by\s+(.+)$`)
	discDir    = regexp.MustCompile(`(?i)^(cd|dis[ck]|disque|part|teil)\s*[-_#.]?\s*\d{1,3}(\s*(of|von|-)\s*\d{1,3})?$`)
	abridged   = regexp.MustCompile(`(?i)(^|[^a-z])abridged([^a-z]|$)`)
)

var languages = map[string]string{
	"german": "GER", "deutsch": "GER", "french": "FRE", "francais": "FRE", "spanish": "SPA", "espanol": "SPA",
	"italian": "ITA", "italiano": "ITA", "dutch": "DUT", "nederlands": "DUT", "polish": "POL", "polski": "POL",
	"portuguese": "POR", "russian": "RUS", "swedish": "SWE", "svenska": "SWE",
}

var folder = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a", "ā", "a", "ç", "c", "č", "c", "ć", "c",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "ě", "e", "ę", "e", "í", "i", "ì", "i", "î", "i", "ï", "i",
	"ł", "l", "ñ", "n", "ń", "n", "ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ø", "o", "ř", "r",
	"š", "s", "ś", "s", "ß", "ss", "ú", "u", "ù", "u", "û", "u", "ü", "u", "ý", "y", "ž", "z", "ź", "z", "ż", "z",
	"'", "", "’", "",
)

// Tokens splits text into plain lower-case words.
func Tokens(s string) []string {
	return strings.FieldsFunc(folder.Replace(strings.ToLower(s)), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func clean(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if !strings.Contains(s, " ") && strings.Count(s, ".") >= 2 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	s = junk.ReplaceAllString(s, " ")
	s = formatTag.ReplaceAllString(s, " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.Trim(spaces.ReplaceAllString(s, " "), " -_,")
}

type query struct {
	words       map[string]bool
	first, last string
}

func newQuery(q string) query {
	t := Tokens(q)
	out := query{words: map[string]bool{}}
	for _, w := range t {
		out.words[w] = true
	}
	if len(t) > 0 {
		out.first, out.last = t[0], t[len(t)-1]
	}
	return out
}

// isAuthor is true when every word was searched for, including the last one and not the first.
func (q query) isAuthor(s string) bool {
	t := Tokens(s)
	hasLast := false
	for _, w := range t {
		if !q.words[w] || w == q.first {
			return false
		}
		hasLast = hasLast || w == q.last
	}
	return hasLast
}

// flip turns "Herbert, Frank" into "Frank Herbert".
func flip(s string) string {
	a, b, ok := strings.Cut(s, ",")
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if !ok || strings.Contains(b, ",") || a == "" || b == "" || len(strings.Fields(a)) > 3 || len(strings.Fields(b)) > 3 {
		return s
	}
	return b + " " + a
}

func (q query) split(text string) (author, title string) {
	parts := dash.Split(text, -1)
	for len(parts) > 1 && trackOnly.MatchString(strings.TrimSpace(parts[0])) {
		parts = parts[1:]
	}
	if len(parts) > 1 {
		for _, i := range []int{0, len(parts) - 1} {
			if q.isAuthor(parts[i]) {
				rest := append(append([]string{}, parts[:i]...), parts[i+1:]...)
				return flip(parts[i]), strings.Join(rest, " - ")
			}
		}
	}
	if m := byAuthor.FindStringSubmatch(text); m != nil && q.isAuthor(m[2]) {
		return flip(m[2]), m[1]
	}
	return "", strings.Join(parts, " - ")
}

// makeTitle names a release from its folders (outermost first) and its own name. fallback is
// used when the name turns out to be only an author or a number.
func makeTitle(q query, dirs []string, name, fallback, format string) string {
	text := clean(name)
	if text == "" || trackOnly.MatchString(text) || q.isAuthor(text) {
		if f := clean(fallback); f != "" {
			dirs, text = append(append([]string{}, dirs...), name), f
		}
	}
	if text == "" || trackOnly.MatchString(text) {
		return ""
	}
	author, title := q.split(text)
	for i := len(dirs) - 1; i >= 0 && author == ""; i-- {
		d := clean(dirs[i])
		if q.isAuthor(d) {
			author = flip(d)
		} else if dash.MatchString(d) {
			author, _ = q.split(d)
		}
	}
	if author == "" {
		title = leadNumber.ReplaceAllString(title, "")
	}
	out := title
	if author != "" && !containsAll(Tokens(title), Tokens(author)) {
		out = author + " - " + leadNumber.ReplaceAllString(title, "")
	}
	if !abridged.MatchString(out) {
		for _, d := range dirs {
			if abridged.MatchString(d) {
				out += " (Abridged)"
				break
			}
		}
	}
	for _, d := range dirs {
		if code := languages[strings.Join(Tokens(d), " ")]; code != "" {
			out += " [" + code + "]"
			break
		}
	}
	if r := []rune(out); len(r) > 300 {
		out = string(r[:300])
	}
	return out + " [" + strings.ToUpper(format) + "]"
}

func containsAll(have, want []string) bool {
	set := map[string]bool{}
	for _, w := range have {
		set[w] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

// commonName is what all file names share once numbers are dropped: "Dune 01", "Dune 02" -> "Dune".
func commonName(names []string) string {
	var common []string
	for i, n := range names {
		var words []string
		for _, w := range strings.Fields(clean(n)) {
			if strings.Trim(w, "0123456789.-()[]#") != "" {
				words = append(words, w)
			}
		}
		if i == 0 {
			common = words
			continue
		}
		k := 0
		for k < len(common) && k < len(words) && strings.EqualFold(common[k], words[k]) {
			k++
		}
		common = common[:k]
	}
	return strings.Trim(strings.Join(common, " "), " -")
}

// SafeName makes a folder name that every system in the chain accepts unchanged.
func SafeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" .-()[]&,'", r) {
			return r
		}
		return ' '
	}, s)
	r := []rune(spaces.ReplaceAllString(s, " "))
	if len(r) > 80 {
		r = r[:80]
	}
	if out := strings.Trim(string(r), " ."); out != "" {
		return out
	}
	return "book"
}
