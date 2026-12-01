package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// TronGrid's JSON is passed through as it is, even where it is not strict.
var lenient = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

// batchRequest is one line of the batch input.
type batchRequest struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Query  map[string]any `json:"query"`
	Body   jsontext.Value `json:"body"`
}

// batchResult is one line of the batch output.
type batchResult struct {
	ID     jsontext.Value `json:"id"`
	Status int            `json:"status,omitzero"`
	Body   jsontext.Value `json:"body,omitzero"`
	// Fingerprint is the page to continue with when a list stopped before its end.
	Fingerprint string `json:"fingerprint,omitzero"`
	Error       *Error `json:"error,omitzero"`
}

type batchOptions struct {
	concurrency int
	all         bool // walk the pages of every request
	maxPages    int
}

func (b batchRequest) request() (Request, error) {
	r := Request{Method: strings.ToUpper(b.Method), Path: b.Path, Body: b.Body}
	if r.Method == "" {
		r.Method = http.MethodGet
		if b.Body != nil {
			r.Method = http.MethodPost
		}
	}
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodPost:
		return r, errorf(kindUsage, "method must be GET or POST, got %q", b.Method)
	case r.Method == http.MethodGet && b.Body != nil:
		return r, errorf(kindUsage, "GET request cannot have a body")
	case r.Method == http.MethodPost && b.Body == nil:
		r.Body = []byte("{}")
	}
	if len(b.Query) > 0 {
		r.Query = url.Values{}
	}
	for name, v := range b.Query {
		switch v := v.(type) {
		case string:
			r.Query.Set(name, v)
		case bool:
			r.Query.Set(name, strconv.FormatBool(v))
		case float64:
			r.Query.Set(name, strconv.FormatFloat(v, 'f', -1, 64))
		default:
			return r, errorf(kindUsage, "query parameter %q must be a string, a number or a boolean", name)
		}
	}
	return r, nil
}

type batchLine struct {
	number int
	data   []byte
}

// runBatch executes the JSONL requests of in and writes the results as JSONL in
// the order they complete: one per request, or one per page with opts.all.
func runBatch(ctx context.Context, c *Client, in io.Reader, out io.Writer, opts batchOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lines := make(chan batchLine)
	var readErr error
	// Not in the group: a read of a terminal cannot be interrupted.
	go func() {
		defer close(lines)
		readErr = readLines(ctx, in, lines)
	}()

	var (
		wg            sync.WaitGroup
		mu            sync.Mutex
		total, failed int
		writeErr      error
	)
	write := func(res batchResult) error {
		data, err := json.Marshal(res, lenient)
		mu.Lock()
		defer mu.Unlock()
		if err == nil && writeErr == nil {
			_, err = out.Write(append(data, '\n'))
		}
		if err != nil && writeErr == nil {
			writeErr = err
			cancel()
		}
		return writeErr
	}
	worker := func() {
		for {
			var line batchLine
			var ok bool
			select {
			case <-ctx.Done():
				return
			case line, ok = <-lines:
				if !ok {
					return
				}
			}

			ok = runLine(ctx, c, line, opts, write)
			mu.Lock()
			total++
			if !ok {
				failed++
			}
			mu.Unlock()
		}
	}
	for range opts.concurrency {
		wg.Go(worker)
	}
	wg.Wait()

	if writeErr != nil {
		return writeErr
	}
	if ctx.Err() != nil {
		return errorf(kindPartial, "interrupted after %d requests, %d failed", total, failed)
	}
	if readErr != nil { // lines is closed, the reader is done
		return fmt.Errorf("read requests: %w", readErr)
	}
	if failed > 0 {
		return errorf(kindPartial, "%d of %d requests failed", failed, total)
	}
	return nil
}

func readLines(ctx context.Context, in io.Reader, lines chan<- batchLine) error {
	r := bufio.NewReader(in)
	for number := 1; ; number++ {
		data, err := r.ReadBytes('\n')
		if data = bytes.TrimSpace(data); len(data) > 0 {
			select {
			case <-ctx.Done():
				return nil
			case lines <- batchLine{number, data}:
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// runLine executes one request and reports whether it succeeded.
func runLine(ctx context.Context, c *Client, line batchLine, opts batchOptions, write func(batchResult) error) (ok bool) {
	res := batchResult{ID: jsontext.Value(strconv.Itoa(line.number))}
	fail := func(err error) bool {
		res.Error = asError(err)
		_ = write(res) // runBatch reports it
		return false
	}

	var b batchRequest
	if err := json.Unmarshal(line.data, &b, json.RejectUnknownMembers(true)); err != nil {
		return fail(errorf(kindUsage, "line %d: %s", line.number, err))
	}
	if b.ID != nil && b.ID.Kind() != 'n' {
		res.ID = b.ID
	}
	if b.Body.Kind() == 'n' { // an explicit null is an absent body
		b.Body = nil
	}
	r, err := b.request()
	if err != nil {
		return fail(err)
	}

	if opts.all {
		if r.Method != http.MethodGet {
			return fail(errorf(kindUsage, "--all needs GET requests"))
		}
		next, failed, err := eachPage(ctx, c, r, opts.maxPages, func(resp *Response, _ page, next string) error {
			return write(batchResult{ID: res.ID, Status: resp.Status, Body: jsonBody(resp.Body), Fingerprint: next})
		})
		if err == nil {
			return true
		}
		res.Fingerprint = next
		if failed != nil {
			res.Status, res.Body = failed.Status, jsonBody(failed.Body)
		}
		return fail(err)
	}

	resp, err := c.Do(ctx, r)
	if err != nil {
		return fail(err)
	}
	res.Status, res.Body = resp.Status, jsonBody(resp.Body)
	if err := resp.Err(); err != nil {
		return fail(err)
	}
	return write(res) == nil
}

// jsonBody returns the body as JSON on one line; text becomes a JSON string.
func jsonBody(body []byte) jsontext.Value {
	v := jsontext.Value(bytes.Clone(body))
	if err := v.Compact(lenient); err == nil && len(v) > 0 {
		return v
	}
	s, err := jsontext.AppendQuote(nil, strings.ToValidUTF8(string(body), "�"))
	if err != nil {
		panic(err) // unreachable: the text is valid UTF-8
	}
	return s
}
