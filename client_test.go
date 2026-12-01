package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeGrid is TronGrid as a round tripper; it records the key of every request.
type fakeGrid struct {
	mu     sync.Mutex
	used   []string
	urls   []string
	answer func(key string, n int) (int, string, error) // n counts requests with this key
}

func (f *fakeGrid) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := r.Header.Get(keyHeader)
	n := 1
	for _, u := range f.used {
		if u == k {
			n++
		}
	}
	f.used = append(f.used, k)
	f.urls = append(f.urls, r.URL.String())
	status, body, err := f.answer(k, n)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func newFakeClient(f *fakeGrid, rps int, timeout time.Duration, keys ...string) *Client {
	c := newClient("https://grid.test", keys, rps, timeout)
	c.http.Transport = f
	return c
}

const suspendedBody = `{"Error":"request rate exceeded the allowed_rps(3), and the query server is suspended for 7 s"}`

func kindOf(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Kind
	}
	return ""
}

func TestDoUsesEveryKeyEqually(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeGrid{answer: func(string, int) (int, string, error) { return 200, `{}`, nil }}
		c := newFakeClient(f, 10, time.Minute, "a", "b", "c")
		start := time.Now()
		for range 9 {
			if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); err != nil {
				t.Fatal(err)
			}
		}
		count := map[string]int{}
		for _, k := range f.used {
			count[k]++
		}
		if count["a"] != 3 || count["b"] != 3 || count["c"] != 3 {
			t.Errorf("keys used %v, want 3 each", count)
		}
		// 3 rounds at 10 rps per key: the first is free.
		if got := time.Since(start); got != 200*time.Millisecond {
			t.Errorf("took %s, want 200ms", got)
		}
	})
}

func TestPoolStartsFromRandomKey(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		k, _ := newPool([]string{"a", "b", "c"}, 1).take()
		seen[k.value] = true
	}
	if len(seen) != 3 {
		t.Errorf("new pools start from %v only", seen)
	}
}

func TestDoSwitchesKeyOnRateLimit(t *testing.T) {
	for _, status := range []int{429, 403} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeGrid{answer: func(k string, _ int) (int, string, error) {
				if k == "limited" {
					return status, suspendedBody, nil
				}
				return 200, `{"ok":1}`, nil
			}}
			c := newFakeClient(f, 1000, time.Minute, "limited", "good")
			start := time.Now()
			for range 4 {
				resp, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"})
				if err != nil || resp.Status != 200 {
					t.Fatalf("status %d: got %v, %v", status, resp, err)
				}
			}
			if got := time.Since(start); got > time.Second {
				t.Errorf("status %d: waited %s instead of switching", status, got)
			}
			if n := len(f.used); n != 5 {
				t.Errorf("status %d: %d requests, want 5: the limited key must rest", status, n)
			}
		})
	}
}

func TestDoWaitsOutSuspension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeGrid{answer: func(_ string, n int) (int, string, error) {
			if n == 1 {
				return 429, suspendedBody, nil
			}
			return 200, `{}`, nil
		}}
		c := newFakeClient(f, 1000, time.Minute, "a")
		start := time.Now()
		if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 7*time.Second {
			t.Errorf("waited %s, want the 7s TronGrid named", got)
		}
	})
}

func TestDoGivesUpWhenNoKeyRecoversInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeGrid{answer: func(string, int) (int, string, error) { return 429, suspendedBody, nil }}
		c := newFakeClient(f, 1000, 20*time.Second, "a", "b")
		start := time.Now()
		_, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"})
		if kindOf(err) != kindRateLimited {
			t.Errorf("got %v, want %s", err, kindRateLimited)
		}
		if got := time.Since(start); got > 20*time.Second {
			t.Errorf("took %s, beyond the timeout", got)
		}
		if n := len(f.used); n != 6 { // at 0s, 7s and 14s
			t.Errorf("%d requests, want 6", n)
		}
	})
}

// The wait for a key is a rate limit also when other requests caused it.
func TestDoReportsWaitingForKeyAsRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeGrid{answer: func(string, int) (int, string, error) { return 200, `{}`, nil }}
		c := newFakeClient(f, 1000, 3*time.Second, "a")
		c.pool.suspend(c.pool.keys[0], time.Minute)
		if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); kindOf(err) != kindRateLimited {
			t.Errorf("got %v, want %s", err, kindRateLimited)
		}
	})
}

// slowGrid answers after a delay, unless the request is canceled first.
type slowGrid time.Duration

func (d slowGrid) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := sleep(r.Context(), time.Duration(d)); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func TestDoSlowAnswer(t *testing.T) {
	for timeout, wantKind := range map[time.Duration]string{5 * time.Minute: "", time.Minute: kindNetwork} {
		synctest.Test(t, func(t *testing.T) {
			c := newClient("https://grid.test", []string{"a"}, 1000, timeout)
			c.http.Transport = slowGrid(45 * time.Second)
			if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); kindOf(err) != wantKind {
				t.Errorf("timeout %s: got %v, want %q", timeout, err, wantKind)
			}
		})
	}
}

func TestDoDropsRejectedKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeGrid{answer: func(k string, _ int) (int, string, error) {
			if k == "dead" {
				return 401, `{"Error":"ApiKey not exists"}`, nil
			}
			return 200, `{}`, nil
		}}
		c := newFakeClient(f, 1000, time.Minute, "dead", "good")
		for range 6 {
			if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); err != nil {
				t.Fatal(err)
			}
			synctest.Sleep(time.Second)
		}
		if n := len(f.used); n != 7 {
			t.Errorf("%d requests, want 7: a rejected key is tried once", n)
		}

		c = newFakeClient(f, 1000, time.Minute, "dead")
		if _, err := c.Do(t.Context(), Request{Method: "GET", Path: "/x"}); kindOf(err) != kindNoKeys {
			t.Errorf("got %v, want %s", err, kindNoKeys)
		}
	})
}

func TestDoRetries(t *testing.T) {
	netErr := errors.New("connection reset")
	tests := []struct {
		name       string
		path       string
		status     int
		err        error
		wantCalls  int
		wantStatus int
		wantKind   string
	}{
		{"5xx", "/x", 502, nil, attempts, 502, ""},
		{"network", "/x", 0, netErr, attempts, 0, kindNetwork},
		{"unauthorized for another reason", "/x", 401, nil, attempts, 401, ""},
		{"forbidden for another reason", "/x", 403, nil, attempts, 403, ""},
		{"client error is final", "/x", 400, nil, 1, 400, ""},
		{"redirect is not followed", "/x", 302, nil, 1, 302, ""},
		{"broadcast 5xx is final", "/wallet/broadcasttransaction", 502, nil, 1, 502, ""},
		{"broadcast network error is final", "/wallet/broadcasthex", 0, netErr, 1, 0, kindNetwork},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fakeGrid{answer: func(string, int) (int, string, error) { return tt.status, "no", tt.err }}
				c := newFakeClient(f, 1000, time.Minute, "a", "b")
				resp, err := c.Do(t.Context(), Request{Method: "POST", Path: tt.path})
				if kindOf(err) != tt.wantKind {
					t.Errorf("error %v, want kind %q", err, tt.wantKind)
				}
				if resp != nil && resp.Status != tt.wantStatus {
					t.Errorf("status %d, want %d", resp.Status, tt.wantStatus)
				}
				if len(f.used) != tt.wantCalls {
					t.Errorf("%d calls, want %d", len(f.used), tt.wantCalls)
				}
			})
		})
	}
}

func TestDoTarget(t *testing.T) {
	tests := []struct {
		path, want string
		query      url.Values
	}{
		{"/v1/x", "https://grid.test/v1/x", nil},
		{"/v1/x?a=1", "https://grid.test/v1/x?a=1", nil},
		{"/v1/x?a=1&b=2", "https://grid.test/v1/x?a=9&b=2", url.Values{"a": {"9"}}},
		{"/v1/x", "https://grid.test/v1/x?a=1%2C2", url.Values{"a": {"1,2"}}},
		{"//evil.test/x", "https://grid.test//evil.test/x", nil},
		{"https://evil.test/x", "", nil},
		{"@evil.test/x", "", nil},
		{"", "", nil},
		{"/%zz", "", nil},
	}
	for _, tt := range tests {
		f := &fakeGrid{answer: func(string, int) (int, string, error) { return 200, `{}`, nil }}
		c := newFakeClient(f, 1000, time.Minute, "a")
		_, err := c.Do(t.Context(), Request{Method: "GET", Path: tt.path, Query: tt.query})
		switch {
		case tt.want == "":
			if kindOf(err) != kindUsage || len(f.urls) != 0 {
				t.Errorf("%q: got %v and %v, want a usage error", tt.path, err, f.urls)
			}
		case err != nil || f.urls[0] != tt.want:
			t.Errorf("%q: got %v, %v, want %s", tt.path, f.urls, err, tt.want)
		}
	}
}

func TestResponseErr(t *testing.T) {
	tests := []struct {
		status   int
		body     string
		wantKind string
		wantMsg  string
	}{
		{200, `{"num":1}`, "", ""},
		{200, `{}`, "", ""},
		{200, `{ "Error" : "spaced"}`, kindRefused, "TronGrid answered 200: spaced"},
		{200, "\n" + `{"Error":"class org.tron: bad"}`, kindRefused, "TronGrid answered 200: class org.tron: bad"},
		{400, `{"success":false}`, kindRefused, `TronGrid answered 400: {"success":false}`},
		{302, "", kindRefused, "TronGrid answered 302: Found"},
		{503, "", kindNetwork, "TronGrid answered 503: Service Unavailable"},
	}
	for _, tt := range tests {
		err := (&Response{Status: tt.status, Body: []byte(tt.body)}).Err()
		if kindOf(err) != tt.wantKind || err != nil && err.Error() != tt.wantMsg {
			t.Errorf("%d %s: got %v, want %s %q", tt.status, tt.body, err, tt.wantKind, tt.wantMsg)
		}
	}
	long := (&Response{Status: 400, Body: []byte(strings.Repeat("я", 1000))}).Err()
	if len(long.Error()) > 400 {
		t.Errorf("message is %d bytes long", len(long.Error()))
	}
}
