package config

import (
	"fmt"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func good() map[string]string {
	return map[string]string{"SLSKD_URL": "http://192.168.1.6:5030/", "SLSKD_API_KEY": "secret-one-1234", "TORZNAB_API_KEY": "secret-two-1234", "QBIT_PASSWORD": "secret-three-1234"}
}

func TestDefaultsAndHiddenSecrets(t *testing.T) {
	c, err := Load(env(good()))
	if err != nil {
		t.Fatal(err)
	}
	if c.SlskdURL != "http://192.168.1.6:5030" || c.DownloadDir != "/downloads/soulseek-requests" || c.KeepDays != 14 {
		t.Error(c)
	}
	for _, f := range []string{"%v", "%+v", "%s", "%#v"} {
		if s := fmt.Sprintf(f, c); strings.Contains(s, "secret-") {
			t.Errorf("%s shows a secret: %s", f, s)
		}
	}
}

func TestProblemsAreNamedWithoutValues(t *testing.T) {
	m := good()
	m["SLSKD_API_KEY"], m["QBIT_PASSWORD"], m["SLSKD_URL"] = "", "short-pw", "192.168.1.6"
	m["KEEP_DAYS"], m["SLSKD_SUBDIR"], m["DOWNLOAD_DIR"] = "lots", "../other", "/"
	_, err := Load(env(m))
	if err == nil {
		t.Fatal("accepted bad settings")
	}
	for _, k := range []string{"SLSKD_API_KEY", "QBIT_PASSWORD", "SLSKD_URL", "KEEP_DAYS", "SLSKD_SUBDIR", "DOWNLOAD_DIR"} {
		if !strings.Contains(err.Error(), k) {
			t.Error("not mentioned:", k)
		}
	}
	if strings.Contains(err.Error(), "short-pw") {
		t.Error("the message shows the password")
	}
}
