package github

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	ghapi "github.com/google/go-github/v93/github"
	"github.com/sirupsen/logrus"
)

const (
	// maxRateLimitWait must exceed an hour, the window after which GitHub resets
	// the rate limit of a token.
	maxRateLimitWait = 75 * time.Minute
	// maxTransientWait bounds retries of network and server errors.
	maxTransientWait = 5 * time.Minute
	// resetMargin allows for clock differences with GitHub.
	resetMargin = 5 * time.Second
)

// retry calls fn until it succeeds, fails permanently, or waiting any longer
// would exceed the limit for the kind of error it returned.
func retry(what string, sleep func(time.Duration), fn func() error) error {
	var limited, transient time.Duration
	for attempt := 0; ; attempt++ {
		err := redact(fn())
		if err == nil {
			return nil
		}

		wait, waited, max := time.Duration(0), &transient, maxTransientWait
		if w, ok := rateLimitWait(err, attempt); ok {
			wait, waited, max = w, &limited, maxRateLimitWait
		} else if isTransient(err) {
			wait = backoff(time.Second, attempt, time.Minute)
		} else {
			return err
		}
		if *waited+wait > max {
			return err
		}
		*waited += wait

		logrus.Warnf("%s failed, retrying in %s: %s", what, wait.Round(time.Second), err)
		sleep(wait)
	}
}

// rateLimitWait returns how long to wait before retrying, and whether err was
// caused by rate limiting at all.
func rateLimitWait(err error, attempt int) (time.Duration, bool) {
	// GitHub asks to wait at least a minute, and longer each time, when a
	// response does not say when to retry.
	fallback := backoff(time.Minute, attempt, 10*time.Minute)

	var primary *ghapi.RateLimitError
	if errors.As(err, &primary) {
		return untilReset(primary.Rate.Reset.Time), true
	}
	var secondary *ghapi.AbuseRateLimitError
	if errors.As(err, &secondary) {
		if secondary.RetryAfter != nil && *secondary.RetryAfter > 0 {
			return *secondary.RetryAfter, true
		}
		return fallback, true
	}

	// go-github does not recognise 429s nor all secondary rate limits.
	var other *ghapi.ErrorResponse
	if !errors.As(err, &other) || other.Response == nil {
		return 0, false
	}
	status, header := other.Response.StatusCode, other.Response.Header
	if status != http.StatusTooManyRequests && status != http.StatusForbidden {
		return 0, false
	}
	if s, err := strconv.Atoi(header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second, true
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if s, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return untilReset(time.Unix(s, 0)), true
		}
	}
	// Any other 403 is a lack of permissions, which waiting does not solve.
	isLimit := status == http.StatusTooManyRequests ||
		strings.Contains(strings.ToLower(other.Message), "rate limit")
	return fallback, isLimit
}

func untilReset(reset time.Time) time.Duration {
	if d := time.Until(reset); d > 0 {
		return d + resetMargin
	}
	return resetMargin
}

func isTransient(err error) bool {
	var resp *ghapi.ErrorResponse
	if errors.As(err, &resp) {
		return resp.Response != nil && resp.Response.StatusCode >= 500
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}

// backoff doubles base for every attempt, up to max.
func backoff(base time.Duration, attempt int, max time.Duration) time.Duration {
	for ; attempt > 0 && base < max; attempt-- {
		base *= 2
	}
	if base > max {
		return max
	}
	return base
}

// redact drops the query from URLs in err, as download links hold credentials.
func redact(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL, _, _ = strings.Cut(urlErr.URL, "?")
	}

	var resp *http.Response
	var (
		other     *ghapi.ErrorResponse
		primary   *ghapi.RateLimitError
		secondary *ghapi.AbuseRateLimitError
	)
	switch {
	case errors.As(err, &other):
		resp = other.Response
	case errors.As(err, &primary):
		resp = primary.Response
	case errors.As(err, &secondary):
		resp = secondary.Response
	}
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		req, u := *resp.Request, *resp.Request.URL
		u.RawQuery = ""
		req.URL = &u
		resp.Request = &req
	}
	return err
}
