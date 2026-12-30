package books

import (
	"strings"
	"testing"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

func resp(user string, files ...string) slskd.Response {
	r := slskd.Response{Username: user, HasFreeUploadSlot: true, UploadSpeed: 1 << 20}
	for _, f := range files {
		r.Files = append(r.Files, slskd.File{Filename: f, Size: 1000 + int64(len(f))})
	}
	return r
}

func titles(q, kind string, rs ...slskd.Response) []string {
	var out []string
	for _, o := range Build(q, kind, rs, time.Now()) {
		out = append(out, o.Title)
	}
	return out
}

func TestTitles(t *testing.T) {
	for _, c := range []struct{ q, path, want string }{
		{"Dune Frank Herbert", `@@abcde\Books\Frank Herbert - Dune.epub`, "Frank Herbert - Dune [EPUB]"},
		{"Dune Frank Herbert", `Books\Dune - Frank Herbert (z-lib.org).epub`, "Frank Herbert - Dune [EPUB]"},
		{"Dune Frank Herbert", `Books\Herbert, Frank\Dune (1965)\Dune.mobi`, "Frank Herbert - Dune [MOBI]"},
		{"Dune Frank Herbert", `Books\Frank_Herbert_-_Dune_Messiah.azw3`, "Frank Herbert - Dune Messiah [AZW3]"},
		{"Dune Frank Herbert", `Books\Dune by Frank Herbert.pdf`, "Frank Herbert - Dune [PDF]"},
		{"Dune Frank Herbert", `Books\Dune.epub`, "Dune [EPUB]"}, // no author in the path: none is made up
		{"Dune Frank Herbert", `Books\Brian Herbert - Dune House Atreides.epub`, "Brian Herbert - Dune House Atreides [EPUB]"},
		{"The Final Empire Brandon Sanderson", `B\Brandon Sanderson - Mistborn 01 - The Final Empire (epub).epub`, "Brandon Sanderson - Mistborn 01 - The Final Empire [EPUB]"},
		{"Emma Jane Austen", `Ebooks\Jane Austen\03 - Emma.epub`, "Jane Austen - Emma [EPUB]"},
		{"Emma Jane Austen", `Ebooks\German\Jane Austen\Emma.epub`, "Jane Austen - Emma [GER] [EPUB]"},
		{"Emma Jane Austen", `Ebooks\Jane.Austen.Emma.1815.epub`, "Jane Austen Emma 1815 [EPUB]"},
		{"Die Tribute Käthe Müller", `X\Kaethe\Käthe Müller - Die Tribute.epub`, "Käthe Müller - Die Tribute [EPUB]"},
		{"Dune", `Books\Frank Herbert - Dune.epub`, "Frank Herbert - Dune [EPUB]"},
		{"Dune Frank Herbert", `Audio\Frank Herbert - Dune (Abridged)\Dune.m4b`, "Frank Herbert - Dune (Abridged) [M4B]"},
	} {
		got := titles(c.q, "", resp("u", c.path))
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.path, got, c.want)
		}
	}
}

// Every word of a title must come from the path, apart from the format and language tags.
func TestTitlesInventNothing(t *testing.T) {
	for _, p := range []string{`a\x.epub`, `Audio\stuff\01.mp3`, `Herbert\Dune\part 1.mp3`, `z\Unknown - file_v2.pdf`} {
		for _, title := range titles("Dune Frank Herbert", "", resp("u", p)) {
			have := " " + strings.Join(Tokens(p), " ") + " "
			for _, w := range Tokens(title[:strings.LastIndex(title, "[")]) {
				if !strings.Contains(have, " "+w+" ") {
					t.Errorf("%q has %q, which is not in %q", title, w, p)
				}
			}
		}
	}
}

func TestAudiobookFolders(t *testing.T) {
	o := Build("Dracula Bram Stoker", Audiobook, []slskd.Response{resp("u",
		`A\Bram Stoker - Dracula\CD1\01.mp3`, `A\Bram Stoker - Dracula\CD1\02.mp3`, `A\Bram Stoker - Dracula\CD2\01.mp3`, `A\Bram Stoker - Dracula\Dracula.epub`)}, time.Now())
	if len(o) != 1 || o[0].Title != "Bram Stoker - Dracula [MP3]" || o[0].Files != 3 || len(o[0].Sources[0].Folders) != 3 {
		t.Fatalf("%+v", o)
	}
	// Loose books in one author folder are separate results.
	if got := titles("Dracula Bram Stoker", Audiobook, resp("u", `A\Bram Stoker\Dracula.m4b`, `A\Bram Stoker\The Lair.m4b`)); len(got) != 2 {
		t.Errorf("%q", got)
	}
	// A folder named only after the author: the title comes from the files.
	if got := titles("Dracula Bram Stoker", Audiobook, resp("u", `A\Bram Stoker\Dracula 01.mp3`, `A\Bram Stoker\Dracula 02.mp3`)); len(got) != 1 || got[0] != "Bram Stoker - Dracula [MP3]" {
		t.Errorf("%q", got)
	}
}

func TestKindFilterAndEmptyFiles(t *testing.T) {
	r := resp("u", `A\Dune.epub`, `A\Dune.m4b`, `A\Dune.jpg`)
	r.Files = append(r.Files, slskd.File{Filename: `B\Dune.pdf`, Size: 0})
	if got := titles("Dune", Ebook, r); len(got) != 1 || got[0] != "Dune [EPUB]" {
		t.Errorf("%q", got)
	}
}

func TestSameFilesShareOneStableHash(t *testing.T) {
	a, b := resp("slow", `x\Frank Herbert - Dune.epub`), resp("fast", `y\Frank Herbert - Dune.epub`)
	a.Files[0].Size, b.Files[0].Size = 5000, 5000
	a.HasFreeUploadSlot, a.QueueLength = false, 30
	o := Build("Dune Frank Herbert", Ebook, []slskd.Response{a, b}, time.Now())
	p := Build("Dune", Ebook, []slskd.Response{b}, time.Now())
	if len(o) != 1 || len(o[0].Sources) != 2 || o[0].Sources[0].User != "fast" || o[0].Hash != p[0].Hash || len(o[0].Hash) != 40 {
		t.Fatalf("%+v", o)
	}
}

func TestSpareCopiesNeedSameTitleFormatAndSize(t *testing.T) {
	mk := func(u, p string, size int64) slskd.Response { r := resp(u, p); r.Files[0].Size = size; return r }
	o := Build("Dune Frank Herbert", Ebook, []slskd.Response{
		mk("a", `x\Frank Herbert - Dune.epub`, 1000), mk("b", `x\Frank Herbert - Dune.epub`, 1100),
		mk("c", `x\Frank Herbert - Dune.epub`, 5000), mk("d", `x\Frank Herbert - Dune.mobi`, 1000), mk("e", `x\Frank Herbert - Dune Messiah.epub`, 1000)}, time.Now())
	for _, x := range o {
		if x.Sources[0].User == "a" && (len(x.Sources) != 2 || x.Sources[1].User != "b") {
			t.Errorf("%+v", x.Sources)
		}
	}
}

func TestAvailabilityOrder(t *testing.T) {
	free, busyFast, long := Source{Free: true}, Source{Queue: 1, Speed: 50 << 20}, Source{Queue: 5000}
	if !(free.Availability() > busyFast.Availability() && busyFast.Availability() > long.Availability() && long.Availability() >= 1) {
		t.Error(free.Availability(), busyFast.Availability(), long.Availability())
	}
}

func TestSearchText(t *testing.T) {
	if got := SearchText(`Ender's Game -"Card", Orson: Scott`); got != "Ender Game Card Orson Scott" {
		t.Errorf("%q", got)
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{`../..\a:b*`: "a b", "...": "book", "Ünï [EPUB]": "Ünï [EPUB]"} {
		if got := SafeName(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
}
