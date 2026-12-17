package tries

import (
	"net/http"
	"time"
)

// Transport asks again for a GET whose answer may pass on its own: the host's 5xx, a 429, or no
// answer at all, after each of Waits in turn. A release download that met a passing outage of the
// host otherwise failed what waited on it, such as a run's statuses. Other methods go once.
type Transport struct {
	Base  http.RoundTripper
	Waits []time.Duration
}

// FetchWaits are the waits between a fetch's tries: about twenty seconds in all.
var FetchWaits = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

// FetchClient is a client for downloads from a release host that tries a passing failure again.
func FetchClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport{Base: http.DefaultTransport, Waits: FetchWaits}}
}

func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if req.Method != http.MethodGet || req.Body != nil && req.Body != http.NoBody {
		return resp, err //nolint:wrapcheck // the base transport's answer, as it gave it
	}

	for _, wait := range t.Waits {
		if !passing(resp, err) {
			break
		}

		if resp != nil {
			resp.Body.Close()
		}

		select {
		case <-req.Context().Done():
			return nil, req.Context().Err() //nolint:wrapcheck // the request's own end
		case <-time.After(wait):
		}

		resp, err = base.RoundTrip(req)
	}

	return resp, err //nolint:wrapcheck // the base transport's answer, as it gave it
}

func passing(resp *http.Response, err error) bool {
	if err != nil {
		return true
	}

	return resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests
}
