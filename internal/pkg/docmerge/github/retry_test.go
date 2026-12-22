package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ghapi "github.com/google/go-github/v93/github"
)

func errorResponse(status int, message string, header map[string]string) error {
	h := http.Header{}
	for k, v := range header {
		h.Set(k, v)
	}
	u, _ := url.Parse("https://example.com/file?token=secret")
	return &ghapi.ErrorResponse{
		Response: &http.Response{StatusCode: status, Header: h, Request: &http.Request{Method: "GET", URL: u}},
		Message:  message,
	}
}

func TestRetry(t *testing.T) {
	inAnHour := fmt.Sprint(time.Now().Add(time.Hour).Unix())
	primary := &ghapi.RateLimitError{
		Rate:     ghapi.Rate{Reset: ghapi.Timestamp{Time: time.Now().Add(time.Hour)}},
		Response: errorResponse(403, "", nil).(*ghapi.ErrorResponse).Response,
	}
	tests := []struct {
		name     string
		err      error
		min, max time.Duration // total time waited before giving up
	}{
		{"primary limit", primary, time.Hour, maxRateLimitWait},
		{"429 with reset", errorResponse(429, "", map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": inAnHour}), 59 * time.Minute, maxRateLimitWait},
		{"429 with retry-after", errorResponse(429, "", map[string]string{"Retry-After": "60"}), time.Hour, maxRateLimitWait},
		{"typed secondary limit", &ghapi.AbuseRateLimitError{Response: errorResponse(403, "", nil).(*ghapi.ErrorResponse).Response}, time.Hour, maxRateLimitWait},
		{"secondary limit", errorResponse(403, "You have exceeded a secondary rate limit", nil), time.Hour, maxRateLimitWait},
		{"server error", errorResponse(502, "", nil), 4 * time.Minute, maxTransientWait},
		{"network error", &url.Error{Op: "Get", URL: "https://example.com", Err: errors.New("reset")}, 4 * time.Minute, maxTransientWait},
		{"forbidden", errorResponse(403, "Resource not accessible", nil), 0, 0},
		{"not found", errorResponse(404, "", nil), 0, 0},
		{"unauthorized", errorResponse(401, "", nil), 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var waited time.Duration
			err := retry("test", func(d time.Duration) { waited += d }, func() error { return tt.err })
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error leaks credentials: %s", err)
			}
			if waited < tt.min || waited > tt.max {
				t.Errorf("waited %s, want between %s and %s", waited, tt.min, tt.max)
			}
		})
	}
}

func newTestAdapter(t *testing.T, srv *httptest.Server) github {
	t.Helper()
	baseURL := srv.URL + "/"
	client, err := ghapi.NewClient(ghapi.WithURLs(&baseURL, nil))
	if err != nil {
		t.Fatal(err)
	}
	return github{client: client, context: context.Background()}
}

func TestDownloadFileFollowsLFSPointer(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/media" {
			fmt.Fprint(w, "image")
			return
		}
		pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 5\n"
		fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q,"download_url":"%s/media"}`,
			base64.StdEncoding.EncodeToString([]byte(pointer)), srv.URL)
	}))
	defer srv.Close()

	localPath := filepath.Join(t.TempDir(), "a.png")
	if err := newTestAdapter(t, srv).DownloadFile("o", "r", "docs/a.png", localPath); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(localPath); string(b) != "image" {
		t.Errorf("content = %q", b)
	}
}

func TestDownloadFileRetriesThrottledDownload(t *testing.T) {
	downloads := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/raw" {
			fmt.Fprintf(w, `{"type":"file","encoding":"none","download_url":"%s/raw"}`, srv.URL)
			return
		}
		if downloads++; downloads == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "429: Too Many Requests", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "hello")
	}))
	defer srv.Close()

	localPath := filepath.Join(t.TempDir(), "a.md")
	if err := newTestAdapter(t, srv).DownloadFile("o", "r", "docs/a.md", localPath); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(localPath); string(b) != "hello" {
		t.Errorf("content = %q", b)
	}
}
