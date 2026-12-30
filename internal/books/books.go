// Package books turns raw Soulseek search results into one entry per book.
package books

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

const (
	Ebook     = "ebook"
	Audiobook = "audiobook"
)

var formats = map[string]string{
	"epub": Ebook, "azw3": Ebook, "mobi": Ebook, "pdf": Ebook,
	"m4b": Audiobook, "mp3": Audiobook, "m4a": Audiobook, "flac": Audiobook,
}

// Source is one user's copy of a book. When Folders is set, the book is everything in those
// folders and the full list is read from the user before downloading: search results can be cut short.
type Source struct {
	User    string       `json:"user"`
	Folders []string     `json:"folders,omitempty"`
	Files   []slskd.File `json:"files"`
	Free    bool         `json:"free"`
	Queue   int64        `json:"queue"`
	Speed   int          `json:"speed"`
}

// Offer is one search result: a book, and every user found with a matching copy, best first.
type Offer struct {
	Hash    string    `json:"hash"`
	Title   string    `json:"title"`
	Kind    string    `json:"kind"`
	Format  string    `json:"format"`
	Size    int64     `json:"size"`
	Files   int       `json:"files"`
	Sources []Source  `json:"sources"`
	Seen    time.Time `json:"seen"`
}

// Availability is what BookOrbit shows as "seeders": higher means the download should start and
// finish sooner. It is never below 1, because BookOrbit hides releases with none.
func (s Source) Availability() int {
	n := 1
	if s.Free {
		n = 20
	} else if s.Queue < 50 {
		n = 10 - int(s.Queue)/5
	}
	n += min(s.Speed/(100*1024), 40) // up to 40 more, reached at about 4 MB/s
	if !s.Free {
		n = min(n, 19) // a free slot always beats a queue
	}
	return max(n, 1)
}

func Dir(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[:i]
	}
	return ""
}
func Base(p string) string { return p[strings.LastIndexAny(p, `\/`)+1:] }
func Ext(p string) string {
	b := Base(p)
	if i := strings.LastIndexByte(b, '.'); i > 0 {
		return strings.ToLower(b[i+1:])
	}
	return ""
}
func stem(p string) string {
	b := Base(p)
	if i := strings.LastIndexByte(b, '.'); i > 0 {
		return b[:i]
	}
	return b
}

// IsDisc reports whether a folder name is just a disc or part number.
func IsDisc(name string) bool { return discDir.MatchString(strings.TrimSpace(name)) }

func segments(p string) []string {
	var out []string
	for i, s := range strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' }) {
		if i == 0 && (strings.HasPrefix(s, "@@") || strings.HasSuffix(s, ":")) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func numbered(name string) bool {
	r := []rune(strings.TrimSpace(name))
	return len(r) > 0 && (unicode.IsDigit(r[0]) || unicode.IsDigit(r[len(r)-1]) || strings.ContainsAny(name, "0123456789"))
}

func withoutDigits(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)), " ")
}

// oneBook decides whether the audio files of one folder are parts of a single book.
func oneBook(files []slskd.File) bool {
	n := 0
	same := map[string]bool{}
	for _, f := range files {
		if numbered(stem(f.Filename)) {
			n++
		}
		same[withoutDigits(stem(f.Filename))] = true
	}
	if Ext(files[0].Filename) == "m4b" { // normally a whole book each, unless only a number differs
		return len(files) > 1 && len(same) == 1
	}
	return n*10 >= len(files)*7
}

// Build groups responses into offers for the wanted kinds ("" means both).
func Build(text, kind string, responses []slskd.Response, now time.Time) []Offer {
	q := newQuery(text)
	offers := map[string]*Offer{}
	keyOf := map[string]string{} // hash -> normalised title, to find matching copies
	add := func(r slskd.Response, dirs []string, name, fallback, format string, folders []string, files []slskd.File) {
		title := makeTitle(q, dirs, name, fallback, format)
		if title == "" {
			return
		}
		var size int64
		for _, f := range files {
			size += f.Size
		}
		key := strings.Join(Tokens(title), " ")
		// The same files from any user give the same hash, so a repeated search finds the same job.
		sum := sha1.Sum([]byte(fmt.Sprintf("bookorbit-slskd-bridge\x00%s\x00%s\x00%d\x00%d", format, strings.ToLower(name), size, len(files))))
		hash := hex.EncodeToString(sum[:])
		o := offers[hash]
		if o == nil {
			o = &Offer{Hash: hash, Title: title, Kind: formats[format], Format: format, Size: size, Files: len(files), Seen: now}
			offers[hash], keyOf[hash] = o, key
		} else if len(title) > len(o.Title) { // the same files, but this user's path says more
			o.Title, keyOf[hash] = title, key
		}
		for _, s := range o.Sources {
			if s.User == r.Username {
				return
			}
		}
		o.Sources = append(o.Sources, Source{User: r.Username, Folders: folders, Files: files, Free: r.HasFreeUploadSlot, Queue: r.QueueLength, Speed: r.UploadSpeed})
	}
	single := func(r slskd.Response, f slskd.File) {
		dirs := segments(Dir(f.Filename))
		fallback := ""
		if len(dirs) > 0 {
			fallback = dirs[len(dirs)-1]
		}
		add(r, dirs, stem(f.Filename), fallback, Ext(f.Filename), nil, []slskd.File{f})
	}

	for _, r := range responses {
		type group struct{ dir, ext string }
		audio := map[group][]slskd.File{}
		for _, f := range r.Files {
			k := formats[Ext(f.Filename)]
			if k == "" || (kind != "" && k != kind) || f.Size <= 0 {
				continue
			}
			if k == Ebook {
				single(r, f)
				continue
			}
			d := Dir(f.Filename)
			if IsDisc(Base(d)) {
				d = Dir(d)
			}
			audio[group{d, Ext(f.Filename)}] = append(audio[group{d, Ext(f.Filename)}], f)
		}
		for g, files := range audio {
			sort.Slice(files, func(i, j int) bool { return files[i].Filename < files[j].Filename })
			discs := Dir(files[0].Filename) != g.dir
			if !discs && !oneBook(files) {
				for _, f := range files {
					single(r, f)
				}
				continue
			}
			dirs := segments(g.dir)
			if len(dirs) == 0 {
				continue
			}
			var names, folders []string
			seen := map[string]bool{}
			for _, f := range files {
				names = append(names, stem(f.Filename))
				if d := Dir(f.Filename); !seen[d] {
					seen[d] = true
					folders = append(folders, d)
				}
			}
			if discs && !seen[g.dir] {
				folders = append([]string{g.dir}, folders...)
			}
			add(r, dirs[:len(dirs)-1], dirs[len(dirs)-1], commonName(names), g.ext, folders, files)
		}
	}

	out := make([]Offer, 0, len(offers))
	for _, o := range offers {
		best(o.Sources)
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Sources[0].Availability(), out[j].Sources[0].Availability()
		if a != b {
			return a > b
		}
		return out[i].Hash < out[j].Hash
	})
	// Then add other users' near-identical copies (same title and format, size within 15%) as spares.
	exact := make([][]Source, len(out))
	for i := range out {
		exact[i] = out[i].Sources
	}
	for i := range out {
		users := map[string]bool{}
		for _, s := range out[i].Sources {
			users[s.User] = true
		}
		var spare []Source
		for j := range out {
			if i == j || keyOf[out[i].Hash] != keyOf[out[j].Hash] || !near(out[i].Size, out[j].Size) {
				continue
			}
			for _, s := range exact[j] {
				if !users[s.User] {
					users[s.User] = true
					spare = append(spare, s)
				}
			}
		}
		best(spare)
		all := append(append([]Source{}, exact[i]...), spare...)
		out[i].Sources = all[:min(len(all), 10)]
	}
	return out
}

func near(a, b int64) bool { return max(a, b)*100 <= min(a, b)*115 }

func best(s []Source) {
	sort.SliceStable(s, func(i, j int) bool { return s[i].Availability() > s[j].Availability() })
}

// SearchText tidies BookOrbit's query for Soulseek, where "-word" would exclude a word.
func SearchText(q string) string {
	q = strings.NewReplacer("'s ", " ", "’s ", " ").Replace(q + " ")
	return strings.Join(strings.FieldsFunc(q, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}

// WantFile reports whether a file from a browsed folder belongs with the book, and whether the
// download can finish without it.
func WantFile(f slskd.File, format string) (want, optional bool) {
	switch e := Ext(f.Filename); e {
	case format:
		return f.Size > 0, false
	case "jpg", "jpeg", "png", "opf", "cue":
		return f.Size > 0 && f.Size < 25<<20, true
	}
	return false, false
}
