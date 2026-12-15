package connector

import (
	"net/http"
	"strconv"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

const (
	retryMaxAttempts = 5
	retryBaseDelay   = 500 * time.Millisecond
	retryMaxDelay    = 30 * time.Second
)

// retryTransport retries requests that Mattermost rejected with 429 (rate
// limited) or a transient 502/503/504, honouring Retry-After and
// X-Ratelimit-Reset. Only requests whose body can be replayed are retried.
type retryTransport struct {
	base  http.RoundTripper
	sleep func(time.Duration) // overridable in tests
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	sleep := t.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for attempt := 0; ; attempt++ {
		resp, err := base.RoundTrip(req)
		if err != nil || !isRetryableStatus(resp.StatusCode) || attempt >= retryMaxAttempts-1 {
			return resp, err
		}
		if req.Body != nil && req.GetBody == nil {
			return resp, nil
		}
		delay := retryDelay(resp, attempt)
		select {
		case <-req.Context().Done():
			return resp, nil
		default:
		}
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return resp, nil
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
		_ = resp.Body.Close()
		sleep(delay)
	}
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func retryDelay(resp *http.Response, attempt int) time.Duration {
	delay := retryBaseDelay << attempt
	for _, h := range []string{"Retry-After", "X-Ratelimit-Reset"} {
		if v := resp.Header.Get(h); v != "" {
			if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
				delay = time.Duration(secs) * time.Second
				break
			}
		}
	}
	if delay > retryMaxDelay {
		delay = retryMaxDelay
	}
	return delay
}

// newMMClient builds a Mattermost API client that retries on rate limiting.
func newMMClient(serverURL string) *model.Client4 {
	c := model.NewAPIv4Client(serverURL)
	c.HTTPClient = &http.Client{Transport: &retryTransport{base: http.DefaultTransport}}
	return c
}
