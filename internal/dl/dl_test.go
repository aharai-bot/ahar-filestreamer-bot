package dl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestCheckURL(t *testing.T) {
	for _, bad := range []string{"--exec=id", "file:///etc/passwd", "http://127.0.0.1/", "http://169.254.169.254/"} {
		if CheckURL(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestCookiesFetchedEveryTime(t *testing.T) {
	hits := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Write([]byte(".example.com\tTRUE\t/\tFALSE\t0\ta\tb\r\n"))
	}))
	defer s.Close()
	t.Setenv("COOKIES_URL", s.URL)
	for range 2 {
		p, err := fetchCookies(context.Background(), t.TempDir(), "COOKIES_URL")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		if !strings.HasPrefix(string(b), "# Netscape") || strings.Contains(string(b), "\r") {
			t.Fatalf("bad file %q", b)
		}
	}
	if hits != 2 {
		t.Fatal("cookies were cached")
	}
}
