// Runs the fake slskd by hand, to try the bridge without Soulseek.
// Usage: go run ./internal/fakeslskd/cmd <address> <key> <downloads folder> <folder with one folder per user>
package main

import (
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/fakeslskd"
)

func main() {
	if len(os.Args) != 5 {
		log.Fatal("usage: <address> <key> <downloads folder> <shares folder>")
	}
	s := fakeslskd.New(os.Args[2], os.Args[3])
	s.Slow = 2 * time.Second
	users, err := os.ReadDir(os.Args[4])
	if err != nil {
		log.Fatal(err)
	}
	for _, u := range users {
		root := filepath.Join(os.Args[4], u.Name())
		share := map[string][]byte{}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			share[strings.ReplaceAll(rel, "/", `\`)], err = os.ReadFile(p)
			return err
		})
		if err != nil {
			log.Fatal(err)
		}
		// Names steer behaviour: "queued-..." never sends, "broken-..." always fails.
		x := &fakeslskd.User{Name: u.Name(), Share: share, Free: true, Speed: 2 << 20, Hold: strings.HasPrefix(u.Name(), "queued-")}
		if strings.HasPrefix(u.Name(), "broken-") {
			x.Fail = map[string]int{}
			for f := range share {
				x.Fail[f] = -1
			}
		}
		s.Add(x)
	}
	log.Fatal(http.ListenAndServe(os.Args[1], s))
}
