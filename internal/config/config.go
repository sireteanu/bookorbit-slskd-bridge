// Package config reads every setting from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds all settings. Secret fields must never be logged; String hides them.
type Config struct {
	Listen       string
	SlskdURL     string
	SlskdKey     string // secret
	TorznabKey   string // secret
	QbitUser     string
	QbitPassword string // secret
	DataDir      string
	DownloadDir  string // where this container and BookOrbit see finished files
	SlskdSubdir  string // the same folder, relative to slskd's own downloads folder

	SearchTime    time.Duration
	EmptyTime     time.Duration
	QueueStall    time.Duration
	TransferStall time.Duration
	RetryUsers    bool
	MaxUsers      int
	KeepDays      int
	Debug         bool
}

const minSecret = 12

// Load reads settings through get (normally os.Getenv).
func Load(get func(string) string) (Config, error) {
	var errs []error
	str := func(k, def string) string {
		if v := strings.TrimSpace(get(k)); v != "" {
			return v
		}
		return def
	}
	num := func(k string, def, lo, hi int) int {
		v := str(k, strconv.Itoa(def))
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s must be a whole number from %d to %d", k, lo, hi))
			return def
		}
		return n
	}
	flag := func(k string, def bool) bool {
		switch strings.ToLower(str(k, strconv.FormatBool(def))) {
		case "true", "yes", "1", "on":
			return true
		case "false", "no", "0", "off":
			return false
		}
		errs = append(errs, fmt.Errorf("%s must be true or false", k))
		return def
	}
	secret := func(k string) string {
		v := get(k)
		if len(v) < minSecret {
			errs = append(errs, fmt.Errorf("%s is required and must be at least %d characters", k, minSecret))
		}
		return v
	}
	c := Config{
		Listen:        str("LISTEN", ":9797"),
		SlskdURL:      strings.TrimRight(str("SLSKD_URL", ""), "/"),
		SlskdKey:      secret("SLSKD_API_KEY"),
		TorznabKey:    secret("TORZNAB_API_KEY"),
		QbitUser:      str("QBIT_USERNAME", "bookorbit"),
		QbitPassword:  secret("QBIT_PASSWORD"),
		DataDir:       str("DATA_DIR", "/config"),
		DownloadDir:   filepath.Clean(str("DOWNLOAD_DIR", "/downloads/soulseek-requests")),
		SlskdSubdir:   strings.Trim(str("SLSKD_SUBDIR", "bookorbit-requests"), "/"),
		SearchTime:    time.Duration(num("SEARCH_SECONDS", 15, 5, 170)) * time.Second,
		EmptyTime:     time.Duration(num("SEARCH_EMPTY_SECONDS", 7, 3, 120)) * time.Second,
		QueueStall:    time.Duration(num("QUEUE_STALL_MINUTES", 240, 5, 100000)) * time.Minute,
		TransferStall: time.Duration(num("TRANSFER_STALL_MINUTES", 15, 1, 100000)) * time.Minute,
		RetryUsers:    flag("RETRY_OTHER_USERS", true),
		MaxUsers:      num("MAX_USERS_PER_BOOK", 3, 1, 10),
		KeepDays:      num("KEEP_DAYS", 14, 0, 3650),
		Debug:         flag("DEBUG", false),
	}
	if u, err := url.Parse(c.SlskdURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		errs = append(errs, errors.New("SLSKD_URL must look like http://192.168.1.6:5030"))
	}
	if !filepath.IsAbs(c.DownloadDir) || c.DownloadDir == "/" {
		errs = append(errs, errors.New("DOWNLOAD_DIR must be a full path and not /"))
	}
	if s := path.Clean(c.SlskdSubdir); s == "." || strings.HasPrefix(s, "..") || s != c.SlskdSubdir || strings.Contains(s, `\`) {
		errs = append(errs, errors.New("SLSKD_SUBDIR must be a folder name inside slskd's downloads folder"))
	}
	return c, errors.Join(errs...)
}

// String lists the settings that are safe to log.
func (c Config) String() string {
	return fmt.Sprintf("listen=%s slskd=%s download_dir=%s slskd_subdir=%s search=%s queue_stall=%s transfer_stall=%s retry_other_users=%t max_users=%d keep_days=%d",
		c.Listen, c.SlskdURL, c.DownloadDir, c.SlskdSubdir, c.SearchTime, c.QueueStall, c.TransferStall, c.RetryUsers, c.MaxUsers, c.KeepDays)
}

// GoString keeps secrets out of %#v as well.
func (c Config) GoString() string { return c.String() }
