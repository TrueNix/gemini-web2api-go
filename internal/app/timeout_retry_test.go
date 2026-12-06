package app

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

// For both http clients, a timeout at either "response headers never arrived" or "halfway through reading the body"
// must be recognized as an upstream timeout; the new protocol's timeout is wrapped with errUpstreamTimeout; other failures don't count.
func TestIsUpstreamTimeout(t *testing.T) {
	slowHead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer slowHead.Close()
	slowBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("first\n"))
		w.(http.Flusher).Flush()
		time.Sleep(3 * time.Second)
	}))
	defer slowBody.Close()

	std := &http.Client{Timeout: time.Second}
	tc, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), tls_client.WithTimeoutSeconds(1))
	if err != nil {
		t.Fatal(err)
	}
	stdGet := func(u string) error {
		resp, err := std.Get(u)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _, err = readBody(resp.Body, nil, time.Now())
		return err
	}
	tlsGet := func(u string) error {
		req, _ := fhttp.NewRequest("GET", u, nil)
		resp, err := tc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _, err = readBody(resp.Body, nil, time.Now())
		return err
	}
	for name, get := range map[string]func(string) error{"stdlib": stdGet, "tls-client": tlsGet} {
		for where, u := range map[string]string{"head": slowHead.URL, "body": slowBody.URL} {
			err := get(u)
			if !isUpstreamTimeout(err) {
				t.Errorf("%s timeout at %s not recognized: %T %v", name, where, err, err)
			}
		}
	}

	if !isUpstreamTimeout(fmt.Errorf("processSession 超时（3m0s）: %w", errUpstreamTimeout)) {
		t.Error("new protocol timeout not recognized")
	}
	for _, e := range []error{nil, errUpstreamFailureReply, errors.New("EOF"),
		fmt.Errorf("upstream returned no content frame (raw 216 bytes)")} {
		if isUpstreamTimeout(e) {
			t.Errorf("should not count as a timeout: %v", e)
		}
	}
	// can't connect (connection refused) isn't a timeout
	slowHead.Close()
	if err := stdGet(slowHead.URL); isUpstreamTimeout(err) {
		t.Errorf("connection refused should not count as a timeout: %v", err)
	}
}
