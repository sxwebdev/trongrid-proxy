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
// maxPages 0 means no limit. It returns the fingerprint of the next page when
// it stopped before the end.
func fetchAll(ctx context.Context, c *Client, r Request, out io.Writer, maxPages int) (next string, err error) {
	u, err := url.Parse(r.Path)
	if err != nil {
		return "", errorf(kindUsage, "invalid path %q", r.Path)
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
			return next, err
		}
		if err := resp.Err(); err != nil {
			return next, err
		}

		var p page
		if err := json.Unmarshal(resp.Body, &p, lenient); err != nil || p.Data == nil {
			return next, errorf(kindUsage, "--all needs a list endpoint of /v1: the answer has no \"data\" array")
		}

		var buf []byte
		for _, item := range p.Data {
			buf = append(append(buf, jsonBody(item)...), '\n')
		}
		if _, err := out.Write(buf); err != nil {
			return next, err
		}

		previous := next
		next = p.Meta.Fingerprint
		switch {
		case next == "":
			return "", nil
		case next == previous:
			return next, errorf(kindRefused, "TronGrid returned the same page twice")
		case n == maxPages:
			return next, nil
		}
		query.Set("fingerprint", next)
	}
}
