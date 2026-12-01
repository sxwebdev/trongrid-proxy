package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	goodKey = "11111111-1111-1111-1111-111111111111"
	deadKey = "22222222-2222-2222-2222-222222222222"
)

// env is a fake TronGrid and a config file pointing at it.
type env struct {
	t      *testing.T
	config string
	url    string
}

func newEnv(t *testing.T, h http.HandlerFunc, keys ...string) *env {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(keyHeader) == deadKey {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"Error":"ApiKey not exists"}`)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	e := &env{t, filepath.Join(t.TempDir(), "config.yaml"), srv.URL}
	if err := saveConfig(e.config, Config{Keys: keys, URL: srv.URL, RPS: 1000}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) run(stdin string, args ...string) (code int, stdout, stderr string) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	args = append([]string{"trongrid-proxy", "--config", e.config}, args...)
	code = run(e.t.Context(), args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

// echo answers with what it received.
func echo(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_, _ = fmt.Fprintf(w, `{"m":%q,"u":%q,"b":%q,"accept":%q}`, r.Method, r.URL.RequestURI(), body, r.Header.Get("Accept"))
}

func TestGetAndPost(t *testing.T) {
	e := newEnv(t, echo, goodKey)
	file := filepath.Join(t.TempDir(), "body.json")
	if err := os.WriteFile(file, []byte(`{"f":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const tail = `,"accept":"application/json"}` + "\n"
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"get", "/v1/x", "-q", "a=1,2", "-q", "b=x=y"}, `{"m":"GET","u":"/v1/x?a=1%2C2&b=x%3Dy","b":""` + tail},
		{[]string{"get", "-q", "a=1", "/v1/x"}, `{"m":"GET","u":"/v1/x?a=1","b":""` + tail},
		{[]string{"post", "/w"}, `{"m":"POST","u":"/w","b":"{}"` + tail},
		{[]string{"post", "/w", "-d", `{"a":1}`}, `{"m":"POST","u":"/w","b":"{\"a\":1}"` + tail},
		{[]string{"post", "/w", "-d", "-"}, `{"m":"POST","u":"/w","b":"{\"in\":1}"` + tail},
		{[]string{"post", "/w", "-d", "@-"}, `{"m":"POST","u":"/w","b":"{\"in\":1}"` + tail},
		{[]string{"post", "/w", "--data", "@" + file}, `{"m":"POST","u":"/w","b":"{\"f\":1}"` + tail},
	}
	for _, tt := range tests {
		code, out, errOut := e.run(`{"in":1}`, tt.args...)
		if code != 0 || out != tt.want || errOut != "" {
			t.Errorf("%v: code %d\n got %s want %s stderr %s", tt.args, code, out, tt.want, errOut)
		}
	}
}

func TestErrorsAndExitCodes(t *testing.T) {
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/node":
			_, _ = io.WriteString(w, `{"Error":"bad address"}`)
		case "/limited":
			w.WriteHeader(429)
		case "/redirect":
			http.Redirect(w, r, "/v1/x", http.StatusFound)
		default:
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"success":false}`)
		}
	}, goodKey)
	empty := newEnv(t, echo)
	dead := newEnv(t, echo, deadKey)

	tests := []struct {
		env     *env
		args    []string
		code    int
		kind    string
		wantOut string
	}{
		{e, []string{"get", "/node"}, 2, kindRefused, "{\"Error\":\"bad address\"}\n"},
		{e, []string{"get", "/bad"}, 2, kindRefused, "{\"success\":false}\n"},
		{e, []string{"get", "/redirect"}, 2, kindRefused, "<a href=\"/v1/x\">Found</a>.\n\n"},
		{e, []string{"--timeout", "1s", "get", "/limited"}, 4, kindRateLimited, ""},
		{e, []string{"--url", "http://127.0.0.1:1", "get", "/x"}, 5, kindNetwork, ""},
		{empty, []string{"get", "/x"}, 3, kindNoKeys, ""},
		{empty, []string{"keys", "validate"}, 3, kindNoKeys, ""},
		{dead, []string{"get", "/x"}, 3, kindNoKeys, ""},
		{e, []string{"get"}, 1, kindUsage, ""},
		{e, []string{"get", "/a", "/b"}, 1, kindUsage, ""},
		{e, []string{"get", "x"}, 1, kindUsage, ""},
		{e, []string{"get", "/x", "-q", "novalue"}, 1, kindUsage, ""},
		{e, []string{"get", "/x", "--all", "--max-pages", "-1"}, 1, kindUsage, ""},
		{e, []string{"get", "/x", "--nope"}, 1, kindUsage, ""},
		{e, []string{"post", "/x", "-d", "{oops"}, 1, kindUsage, ""},
		{e, []string{"post", "/x", "-d", "@/does/not/exist"}, 1, kindUsage, ""},
		{e, []string{"--timeout", "0s", "get", "/x"}, 1, kindUsage, ""},
		{e, []string{"--timeout", "0s", "keys", "validate"}, 1, kindUsage, ""},
		{e, []string{"keys", "add", "ключключключ"}, 1, kindUsage, ""},
		{e, []string{"keys", "add", "\xff\xfe\xff\xfe\xff\xfe\xff\xfe\xff\xfe\xff\xfe\xff\xfe\xff\xfe"}, 1, kindUsage, ""},
		{e, []string{"--url", "nope", "get", "/x"}, 1, kindUsage, ""},
		{e, []string{"batch", "-c", "0"}, 1, kindUsage, ""},
		{e, []string{"batch", "--all", "--max-pages", "-1"}, 1, kindUsage, ""},
		{e, []string{"batch", "-f", "/does/not/exist"}, 1, kindUsage, ""},
		{e, []string{"serve", "-l", "nope"}, 1, kindUsage, ""},
		{e, []string{"bogus"}, 1, kindUsage, ""},
		{e, []string{"keys", "bogus"}, 1, kindUsage, ""},
		{e, []string{"keys", "remove"}, 1, kindUsage, ""},
		{e, []string{"keys", "remove", "absent"}, 1, kindUsage, ""},
		{e, []string{"keys", "add", "with space"}, 1, kindUsage, ""},
		{e, []string{"keys", "add"}, 1, kindUsage, ""},
		{e, []string{"keys", "add", ","}, 1, kindUsage, ""},
	}
	for _, tt := range tests {
		code, out, errOut := tt.env.run("", tt.args...)
		var got struct{ Error Error }
		if err := json.Unmarshal([]byte(errOut), &got, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Errorf("%v: stderr is not JSON: %s", tt.args, errOut)
		}
		if code != tt.code || got.Error.Kind != tt.kind || out != tt.wantOut {
			t.Errorf("%v: code %d, stdout %q, stderr %s; want %d %s %q", tt.args, code, out, errOut, tt.code, tt.kind, tt.wantOut)
		}
	}
}

func TestGetAll(t *testing.T) {
	var seen []string
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RawQuery)
		switch {
		case r.URL.Path == "/notalist":
			_, _ = io.WriteString(w, `{"num":1}`)
		case r.URL.Path == "/loop":
			_, _ = io.WriteString(w, `{"data":[],"meta":{"fingerprint":"f"}}`)
		case r.URL.Query().Get("fingerprint") == "":
			_, _ = io.WriteString(w, `{"data":[{"n": 1},{"n":12345678901234567890}],"meta":{"fingerprint":"p2"}}`)
		case r.URL.Path == "/breaks":
			w.WriteHeader(400)
		default:
			_, _ = io.WriteString(w, `{"data":[{"n":3}],"meta":{}}`)
		}
	}, goodKey)
	const page1 = "{\"n\":1}\n{\"n\":12345678901234567890}\n"

	code, out, errOut := e.run("", "get", "/v1/x?a=1", "--all", "-q", "b=2")
	if code != 0 || out != page1+"{\"n\":3}\n" || errOut != "" {
		t.Errorf("code %d\n%s%s", code, out, errOut)
	}
	if want := []string{"a=1&b=2&limit=200", "a=1&b=2&fingerprint=p2&limit=200"}; !slices.Equal(seen, want) {
		t.Errorf("queries %v, want %v", seen, want)
	}

	code, out, errOut = e.run("", "get", "/v1/x", "--all", "--max-pages", "1", "-q", "limit=5")
	if code != 0 || out != page1 || !strings.Contains(errOut, "fingerprint=p2") {
		t.Errorf("max-pages: code %d\n%s%s", code, out, errOut)
	}
	if last := seen[len(seen)-1]; last != "limit=5" {
		t.Errorf("query %q: the limit was overridden", last)
	}

	// What was fetched stays, and the way to go on is named.
	code, out, errOut = e.run("", "get", "/breaks", "--all")
	if code != 2 || out != page1 || !strings.Contains(errOut, "fingerprint=p2") {
		t.Errorf("failure: code %d\n%s%s", code, out, errOut)
	}
	if code, _, _ = e.run("", "get", "/notalist", "--all"); code != 1 {
		t.Errorf("not a list: code %d", code)
	}
	if code, _, _ = e.run("", "get", "/loop", "--all"); code != 2 {
		t.Errorf("a loop: code %d", code)
	}
}

func TestBatch(t *testing.T) {
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `oops`)
		default:
			echo(w, r)
		}
	}, goodKey, deadKey)

	in := `{"path":"/plain"}

{"id":"s","path":"/q","query":{"n":1700000000000,"s":"x","b":true}}
{"id":3,"path":"/body","body":{"num": 1}}
{"id":4,"method":"post","path":"/empty"}
{"id":5,"path":"/fail"}
{"id":6,"method":"PUT","path":"/x"}
{"id":7,"method":"GET","path":"/x","body":{}}
{"id":8,"path":"/x","query":{"a":[1]}}
{"id":9,"pth":"/x"}
not json
{"id":"rel","path":"relative"}
{"id":null,"path":"/null","body":null,"query":null}`
	code, out, errOut := e.run(in, "batch")
	if code != 6 || !strings.Contains(errOut, "7 of 12 requests failed") {
		t.Errorf("code %d, stderr %s", code, errOut)
	}

	type result struct {
		ID     any
		Status int
		Body   any
		Error  *Error
	}
	got := map[string]result{}
	for line := range strings.Lines(out) {
		var r result
		if err := json.Unmarshal([]byte(line), &r, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatalf("%s: %s", line, err)
		}
		got[fmt.Sprint(r.ID)] = r
	}
	for id, want := range map[string]string{
		"1": "GET /plain ", "s": "GET /q?b=true&n=1700000000000&s=x ", "3": `POST /body {"num":1}`, "4": "POST /empty {}", "13": "GET /null ",
	} {
		body, _ := got[id].Body.(map[string]any)
		sent, _ := body["b"].(string)
		sent = strings.ReplaceAll(sent, ": ", ":")
		if s := fmt.Sprint(body["m"], " ", body["u"], " ", sent); s != want || got[id].Status != 200 || got[id].Error != nil {
			t.Errorf("id %s: got %q, %+v, want %q", id, s, got[id], want)
		}
	}
	if r := got["5"]; r.Status != 400 || r.Body != "oops" || r.Error == nil || r.Error.Kind != kindRefused {
		t.Errorf("id 5: %+v", r)
	}
	for _, id := range []string{"6", "7", "8", "10", "11", "rel"} { // 10 and 11 are line numbers
		if r := got[id]; r.Error == nil || r.Error.Kind != kindUsage {
			t.Errorf("id %s: %+v", id, r)
		}
	}
}

func TestBatchFromFile(t *testing.T) {
	e := newEnv(t, echo, goodKey)
	file := filepath.Join(t.TempDir(), "in.jsonl")
	var in strings.Builder
	for i := range 200 {
		_, _ = fmt.Fprintf(&in, "{\"id\":%d,\"path\":\"/x\"}\n", i)
	}
	if err := os.WriteFile(file, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.run("", "batch", "-f", file, "-c", "20")
	if n := strings.Count(out, "\n"); code != 0 || n != 200 {
		t.Errorf("code %d, %d results, %s", code, n, errOut)
	}
}

// list serves three pages of every path, /breaks fails on the second one.
func list(w http.ResponseWriter, r *http.Request) {
	fp := r.URL.Query().Get("fingerprint")
	switch {
	case r.URL.Path == "/notalist":
		_, _ = io.WriteString(w, `{"num":1}`)
	case r.URL.Path == "/empty":
		_, _ = io.WriteString(w, `{"data":[],"meta":{}}`)
	case r.URL.Path == "/breaks" && fp == "p2":
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"success":false}`)
	case fp == "":
		_, _ = fmt.Fprintf(w, "{\"data\": [12345678901234567890],\n \"u\":%q,\"meta\":{\"fingerprint\":\"p2\"}}", r.URL.RequestURI())
	case fp == "p2":
		_, _ = fmt.Fprintf(w, `{"data":[2],"u":%q,"meta":{"fingerprint":"p3"}}`, r.URL.RequestURI())
	default:
		_, _ = fmt.Fprintf(w, `{"data":[3],"u":%q,"meta":{}}`, r.URL.RequestURI())
	}
}

// byID groups the output lines of a batch by id, keeping their order.
func byID(t *testing.T, out string) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for line := range strings.Lines(out) {
		var r struct {
			ID jsontext.Value `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%s: %s", line, err)
		}
		got[string(r.ID)] = append(got[string(r.ID)], strings.TrimSuffix(line, "\n"))
	}
	return got
}

func TestBatchAll(t *testing.T) {
	e := newEnv(t, list, goodKey, deadKey)
	in := `{"id":"a","path":"/v1/a?x=1","query":{"y":2}}
{"id":"resumed","path":"/v1/b","query":{"fingerprint":"p3","limit":5}}
{"id":"empty","path":"/empty"}
{"id":"breaks","path":"/breaks"}
{"id":"broken","path":"/breaks","query":{"fingerprint":"p2"}}
{"id":"notalist","path":"/notalist"}
{"id":"post","path":"/v1/x","body":{}}
{"id":"badpath","path":"/%zz"}`
	code, out, errOut := e.run(in, "batch", "--all")
	if code != 6 || !strings.Contains(errOut, "5 of 8 requests failed") {
		t.Errorf("code %d, stderr %s", code, errOut)
	}

	const breaksPage1 = `{"id":"breaks","status":200,"body":{"data":[12345678901234567890],"u":"/breaks?limit=200","meta":{"fingerprint":"p2"}}}`
	got := byID(t, out)
	for id, want := range map[string][]string{
		"a": {
			`{"id":"a","status":200,"body":{"data":[12345678901234567890],"u":"/v1/a?limit=200&x=1&y=2","meta":{"fingerprint":"p2"}}}`,
			`{"id":"a","status":200,"body":{"data":[2],"u":"/v1/a?fingerprint=p2&limit=200&x=1&y=2","meta":{"fingerprint":"p3"}}}`,
			`{"id":"a","status":200,"body":{"data":[3],"u":"/v1/a?fingerprint=p3&limit=200&x=1&y=2","meta":{}}}`,
		},
		"resumed": {`{"id":"resumed","status":200,"body":{"data":[3],"u":"/v1/b?fingerprint=p3&limit=5","meta":{}}}`},
		"empty":   {`{"id":"empty","status":200,"body":{"data":[],"meta":{}}}`},
	} {
		if lines := got[`"`+id+`"`]; !slices.Equal(lines, want) {
			t.Errorf("%s:\n%s", id, strings.Join(lines, "\n"))
		}
	}

	type failure struct {
		Status      int
		Body        jsontext.Value
		Fingerprint string
		Error       Error
	}
	last := func(id string, lines int) (f failure) {
		t.Helper()
		l := got[`"`+id+`"`]
		if len(l) != lines {
			t.Fatalf("%s: %d lines, want %d: %v", id, len(l), lines, l)
		}
		if err := json.Unmarshal([]byte(l[lines-1]), &f, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
		return f
	}
	// What was fetched stays, and the way to go on is named.
	if first := got[`"breaks"`][0]; first != breaksPage1 {
		t.Errorf("breaks: %s", first)
	}
	for id, lines := range map[string]int{"breaks": 2, "broken": 1} {
		f := last(id, lines)
		if f.Status != 400 || string(f.Body) != `{"success":false}` || f.Fingerprint != "p2" || f.Error.Kind != kindRefused {
			t.Errorf("%s: %+v", id, f)
		}
	}
	for _, id := range []string{"notalist", "post", "badpath"} {
		if f := last(id, 1); f.Error.Kind != kindUsage || f.Fingerprint != "" {
			t.Errorf("%s: %+v", id, f)
		}
	}
}

func TestBatchAllMaxPages(t *testing.T) {
	e := newEnv(t, list, goodKey)
	for pages, want := range map[string]struct {
		lines int
		next  string
	}{"1": {1, "p2"}, "2": {2, "p3"}, "3": {3, ""}, "4": {3, ""}, "0": {3, ""}} {
		code, out, errOut := e.run(`{"path":"/v1/x"}`, "batch", "--all", "--max-pages", pages)
		lines := byID(t, out)["1"]
		if code != 0 || errOut != "" || len(lines) != want.lines {
			t.Errorf("%s: code %d %s\n%s", pages, code, errOut, out)
			continue
		}
		for i, line := range lines {
			var r struct {
				Fingerprint string `json:"fingerprint"`
			}
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatal(err)
			}
			next := ""
			if i == len(lines)-1 {
				next = want.next
			}
			if r.Fingerprint != next {
				t.Errorf("%s pages: line %d has fingerprint %q, want %q", pages, i, r.Fingerprint, next)
			}
		}
	}
}

// Pages of one list are in order and whole, also next to other lists.
func TestBatchAllParallel(t *testing.T) {
	e := newEnv(t, list, goodKey)
	var in strings.Builder
	for i := range 100 {
		_, _ = fmt.Fprintf(&in, "{\"id\":%d,\"path\":\"/v1/%d\"}\n", i, i)
	}
	code, out, errOut := e.run(in.String(), "batch", "--all", "-c", "20")
	if code != 0 {
		t.Fatalf("code %d %s", code, errOut)
	}
	got := byID(t, out)
	for i := range 100 {
		lines := got[fmt.Sprint(i)]
		if len(lines) != 3 {
			t.Fatalf("%d: %v", i, lines)
		}
		for n, part := range []string{"?limit", "?fingerprint=p2&", "?fingerprint=p3&"} {
			if !strings.Contains(lines[n], fmt.Sprintf(`"u":"/v1/%d%s`, i, part)) {
				t.Errorf("%d: line %d is %s", i, n, lines[n])
			}
		}
	}
}

type brokenWriter struct{ calls int }

func (w *brokenWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, io.ErrClosedPipe
}

// A list without an end must not go on when nobody reads the output.
func TestBatchStopsWhenOutputBreaks(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":[],"meta":{"fingerprint":"%d"}}`, requests.Add(1))
	}))
	defer srv.Close()

	for _, all := range []bool{false, true} {
		requests.Store(0)
		out := &brokenWriter{}
		c := newClient(srv.URL, []string{"a"}, 1000, time.Minute)
		in := strings.NewReader(strings.Repeat("{\"path\":\"/x\"}\n", 50))
		err := runBatch(t.Context(), c, in, out, batchOptions{concurrency: 1, all: all})
		if !errors.Is(err, io.ErrClosedPipe) || requests.Load() != 1 || out.calls != 1 {
			t.Errorf("all %v: %v, %d requests, %d writes", all, err, requests.Load(), out.calls)
		}
	}
}

func TestBatchStopsOnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	in, w := io.Pipe() // never closed, like a terminal
	defer func() { _ = w.Close() }()
	time.AfterFunc(50*time.Millisecond, cancel)

	c := newClient("http://127.0.0.1:1", []string{"a"}, 10, time.Minute)
	done := make(chan error)
	go func() { done <- runBatch(ctx, c, in, io.Discard, batchOptions{concurrency: 2}) }()
	select {
	case err := <-done:
		if kindOf(err) != kindPartial {
			t.Errorf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
}

func TestServe(t *testing.T) {
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(keyHeader) != goodKey {
			t.Errorf("key %q reached TronGrid", r.Header.Get(keyHeader))
		}
		w.Header().Set("Content-Type", "application/x-test")
		w.WriteHeader(http.StatusTeapot)
		echo(w, r)
	}, goodKey)
	proxy := httptest.NewServer(proxyHandler(newClient(e.url, []string{goodKey}, 1000, time.Minute)))
	defer proxy.Close()

	do := func(method, path, body string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(keyHeader, "client-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(data)
	}

	resp, body := do("POST", "/w/x?a=%2F", `{"n":1}`)
	if resp.StatusCode != http.StatusTeapot || resp.Header.Get("Content-Type") != "application/x-test" ||
		!strings.Contains(body, `"u":"/w/x?a=%2F","b":"{\"n\":1}"`) {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if resp, _ = do("DELETE", "/x", ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: %d", resp.StatusCode)
	}
	if resp, _ = do("POST", "/x", strings.Repeat("x", maxServeBody+1)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("huge body: %d", resp.StatusCode)
	}
}

func TestServeReportsFailures(t *testing.T) {
	for name, tt := range map[string]struct {
		c    *Client
		want int
	}{
		"no keys": {newClient("http://127.0.0.1:1", nil, 1, time.Minute), 503},
		"network": {newClient("http://127.0.0.1:1", []string{"a"}, 1000, time.Minute), 502},
		"limited": {newFakeClient(&fakeGrid{answer: func(string, int) (int, string, error) { return 429, "", nil }}, 1000, time.Second, "a"), 429},
	} {
		w := httptest.NewRecorder()
		proxyHandler(tt.c).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/x", nil))
		if w.Code != tt.want || !strings.HasPrefix(w.Body.String(), `{"Error":`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestServeStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := serve(ctx, newClient("http://x", []string{"a"}, 1, time.Second), "127.0.0.1:0", io.Discard); err != nil {
		t.Error(err)
	}
}

func TestKeysCommands(t *testing.T) {
	e := newEnv(t, echo)
	if code, out, _ := e.run("", "keys", "add", goodKey, goodKey); code != 0 || !strings.Contains(out, `"added": 1`) {
		t.Errorf("add: %d %s", code, out)
	}
	if code, out, _ := e.run(deadKey+"\n\n"+goodKey+"\n", "keys", "add"); code != 0 || !strings.Contains(out, `"total": 2`) {
		t.Errorf("add from stdin: %d %s", code, out)
	}
	code, out, _ := e.run("", "keys", "list")
	if code != 0 || strings.Contains(out, goodKey) || !strings.Contains(out, "1111…1111") || !strings.Contains(out, e.config) {
		t.Errorf("list: %d %s", code, out)
	}
	if code, out, _ := e.run("", "keys", "remove", deadKey); code != 0 || !strings.Contains(out, `"total": 1`) {
		t.Errorf("remove: %d %s", code, out)
	}
	if cfg, err := loadConfig(e.config); err != nil || !slices.Equal(cfg.Keys, []string{goodKey}) || cfg.URL != e.url {
		t.Errorf("config %+v, %v", cfg, err)
	}
}

func TestKeysValidate(t *testing.T) {
	const limitedKey, brokenKey = "33333333-3333-3333-3333-333333333333", "44444444-4444-4444-4444-444444444444"
	e := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get(keyHeader) {
		case limitedKey:
			w.WriteHeader(429)
		case brokenKey:
			w.WriteHeader(500)
		default:
			_, _ = io.WriteString(w, `{"num":1}`)
		}
	}, goodKey, deadKey, limitedKey, brokenKey)
	keys := func() []string {
		cfg, err := loadConfig(e.config)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Keys
	}

	code, out, errOut := e.run("", "--timeout", "4s", "keys", "validate", "--dry-run")
	if code != 0 || !strings.Contains(out, `"removed": 0`) || len(keys()) != 4 {
		t.Errorf("dry run: %d %s %s", code, out, errOut)
	}

	code, out, errOut = e.run("", "--timeout", "4s", "keys", "validate")
	for _, want := range []string{`"valid": 1`, `"invalid": 1`, `"unknown": 2`, `"removed": 1`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
	if code != 0 || strings.Contains(out+errOut, deadKey) {
		t.Errorf("%d %s", code, errOut)
	}
	if want := []string{goodKey, limitedKey, brokenKey}; !slices.Equal(keys(), want) {
		t.Errorf("keys %v, want %v", keys(), want)
	}
	backup, err := loadConfig(e.config + ".bak")
	if err != nil || !slices.Equal(backup.Keys, []string{goodKey, deadKey, limitedKey, brokenKey}) {
		t.Errorf("backup %v, %v", backup.Keys, err)
	}
	if info, err := os.Stat(e.config + ".bak"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode %v, %v", info.Mode(), err)
	}
}

func TestKeysAddSeparators(t *testing.T) {
	want := []string{"k1", "k2", "k3"}
	for name, tt := range map[string]struct {
		stdin string
		args  []string
	}{
		"args":               {"", []string{"k1", "k2", "k3"}},
		"commas":             {"", []string{"k1,k2,k3"}},
		"commas and spaces":  {"", []string{"k1,", "k2 , k3,", ""}},
		"mixed args":         {"", []string{"k1,k2", "k3"}},
		"stdin lines":        {"k1\r\nk2\n\nk3", nil},
		"stdin commas":       {"k1, k2,k3\n", nil},
		"stdin both":         {"k1,k2,\nk3\n", nil},
		"duplicates, commas": {"", []string{"k1,k2,k1,k3"}},
	} {
		e := newEnv(t, echo)
		code, _, errOut := e.run(tt.stdin, append([]string{"keys", "add"}, tt.args...)...)
		cfg, err := loadConfig(e.config)
		if code != 0 || err != nil || !slices.Equal(cfg.Keys, want) {
			t.Errorf("%s: code %d, keys %v, %v %s", name, code, cfg.Keys, err, errOut)
		}
	}
}

// A wrong url must not cost the user all keys.
func TestKeysValidateRefusesEndpointThatRejectsEveryone(t *testing.T) {
	e := newEnv(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }, goodKey)
	code, _, _ := e.run("", "keys", "validate")
	cfg, err := loadConfig(e.config)
	if code != 2 || err != nil || len(cfg.Keys) != 1 {
		t.Errorf("code %d, keys %v, %v", code, cfg.Keys, err)
	}
}

func TestHelp(t *testing.T) {
	e := newEnv(t, echo)
	for _, args := range [][]string{{}, {"--help"}, {"keys"}, {"batch", "--help"}} {
		if code, out, errOut := e.run("", args...); code != 0 || !strings.Contains(out, "USAGE") || errOut != "" {
			t.Errorf("%v: %d %s %s", args, code, out, errOut)
		}
	}
}
