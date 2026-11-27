package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestKindValid(t *testing.T) {
	for _, k := range []Kind{KindLive, KindMovie, KindSeries} {
		if !k.Valid() {
			t.Errorf("expected %q to be valid", k)
		}
	}
	for _, k := range []Kind{"", "episode", "vod", "unknown"} {
		if k.Valid() {
			t.Errorf("expected %q to be invalid", k)
		}
	}
}

func TestListStringRedactsCredentials(t *testing.T) {
	l := List{
		ID:        42,
		Name:      "Main",
		BaseURL:   "http://provider.example:8080",
		Username:  "mySecretUser99",
		Password:  "mySuperSecretPass!",
		MaxConns:  1,
		Enabled:   true,
		SyncedAt:  time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC),
		LastError: "mySecretUser99 mySuperSecretPass!",
	}

	formats := []string{
		fmt.Sprint(l),
		fmt.Sprintf("%s", l),
		fmt.Sprintf("%v", l),
		fmt.Sprintf("%+v", l),
		fmt.Sprintf("%#v", l),
	}
	for _, rendered := range formats {
		if strings.Contains(rendered, l.Username) {
			t.Errorf("rendered output %q leaks Username", rendered)
		}
		if strings.Contains(rendered, l.Password) {
			t.Errorf("rendered output %q leaks Password", rendered)
		}
	}
}

func TestProfileStringRedactsCredentials(t *testing.T) {
	p := Profile{
		ID:       7,
		Name:     "Salotto",
		Username: "tvSecretUser",
		Password: "tvSecretPassword",
		ListIDs:  []ListID{1, 2},
		Enabled:  true,
	}
	for _, rendered := range []string{fmt.Sprint(p), fmt.Sprintf("%+v", p), fmt.Sprintf("%#v", p)} {
		if strings.Contains(rendered, p.Username) || strings.Contains(rendered, p.Password) {
			t.Errorf("rendered profile %q leaks credentials", rendered)
		}
	}
}
