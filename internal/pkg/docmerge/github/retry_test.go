package github

import (
	"context"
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

	ghapi "github.com/google/go-github/v49/github"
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

func TestDownloadFileRetriesThrottledDownload(t *testing.T) {
	downloads := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/raw" {
			fmt.Fprintf(w, `[{"name":"a.md","download_url":"%s/raw"}]`, srv.URL)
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

	client := ghapi.NewClient(nil)
	client.BaseURL, _ = url.Parse(srv.URL + "/")
	localPath := filepath.Join(t.TempDir(), "a.md")
	if err := (github{client: client, context: context.Background()}).DownloadFile("o", "r", "docs/a.md", localPath); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(localPath); string(b) != "hello" {
		t.Errorf("content = %q", b)
	}
}
