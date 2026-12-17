package tries

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(body)
}

// A GET that meets the host's 5xx or 429 goes again until it is answered; a 404 is the answer.
func TestTransportAsksAgainForAPassingFailure(t *testing.T) {
	var calls atomic.Int32

	answers := []int{http.StatusGatewayTimeout, http.StatusTooManyRequests, http.StatusOK}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1

		if strings.HasSuffix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.WriteHeader(answers[min(n, len(answers)-1)])

		if _, err := io.WriteString(w, "sums"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	c := &http.Client{Transport: Transport{Waits: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}}}

	if code, body := get(t, c, srv.URL+"/SHA256SUMS"); code != http.StatusOK || body != "sums" || calls.Load() != 3 {
		t.Fatalf("after a 504 and a 429: %d %q in %d calls", code, body, calls.Load())
	}

	calls.Store(0)

	if code, _ := get(t, c, srv.URL+"/missing"); code != http.StatusNotFound || calls.Load() != 1 {
		t.Fatalf("a 404 went again: %d in %d calls", code, calls.Load())
	}
}

// Tries run out: the last answer stands.
func TestTransportGivesTheLastAnswerWhenTriesRunOut(t *testing.T) {
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	c := &http.Client{Transport: Transport{Waits: []time.Duration{time.Millisecond, time.Millisecond}}}

	if code, _ := get(t, c, srv.URL); code != http.StatusBadGateway || calls.Load() != 3 {
		t.Fatalf("%d in %d calls", code, calls.Load())
	}
}
