package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net/url"
)

// maxPageSize is the largest page TronGrid's /v1 endpoints serve.
const maxPageSize = "200"

type page struct {
	Data []jsontext.Value `json:"data"`
	Meta struct {
		Fingerprint string `json:"fingerprint"`
	} `json:"meta"`
}

// fetchAll walks a /v1 list from page to page and writes its items as JSONL.
// It returns the fingerprint of the next page when it stopped before the end.
func fetchAll(ctx context.Context, c *Client, r Request, out io.Writer, maxPages int) (next string, err error) {
	next, _, err = eachPage(ctx, c, r, maxPages, func(_ *Response, p page, _ string) error {
		var buf []byte
		for _, item := range p.Data {
			buf = append(append(buf, jsonBody(item)...), '\n')
		}
		_, err := out.Write(buf)
		return err
	})
	return next, err
}

// eachPage walks a /v1 list from page to page; maxPages 0 means no limit. emit
// gets every page, and with the last one before maxPages the fingerprint of the
// page after it. When it stops before the end, it returns the fingerprint of the
// next page, and the answer that is not a page if there was one.
func eachPage(ctx context.Context, c *Client, r Request, maxPages int, emit func(resp *Response, p page, next string) error) (next string, failed *Response, err error) {
	u, err := url.Parse(r.Path)
	if err != nil {
		return "", nil, errorf(kindUsage, "invalid path %q", r.Path)
	}
	query := u.Query()
	maps.Copy(query, r.Query)
	if !query.Has("limit") {
		query.Set("limit", maxPageSize)
	}
	r.Path, r.Query = u.EscapedPath(), query

	next = query.Get("fingerprint")
	for n := 1; ; n++ {
		resp, err := c.Do(ctx, r)
		if err != nil {
			return next, nil, err
		}
		if err := resp.Err(); err != nil {
			return next, resp, err
		}
		var p page
		if err := json.Unmarshal(resp.Body, &p, lenient); err != nil || p.Data == nil {
			return next, resp, errorf(kindUsage, "--all needs a list endpoint of /v1: the answer has no \"data\" array")
		}

		rest := ""
		if n == maxPages {
			rest = p.Meta.Fingerprint
		}
		if err := emit(resp, p, rest); err != nil {
			return next, nil, err
		}

		previous := next
		next = p.Meta.Fingerprint
		switch {
		case next == "":
			return "", nil, nil
		case next == previous:
			return next, nil, errorf(kindRefused, "TronGrid returned the same page twice")
		case n == maxPages:
			return next, nil, nil
		}
		query.Set("fingerprint", next)
	}
}
