package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	keyHeader = "TRON-PRO-API-KEY"

	// attempts bounds the tries of a request that fails for another reason than
	// a rate limit. Rate limits are waited out until the timeout.
	attempts       = 3
	attemptTimeout = 30 * time.Second // more when the timeout allows it
	retryDelay     = 500 * time.Millisecond

	// suspension is TronGrid's own penalty for exceeding the rate, used when the
	// answer does not name one.
	suspension = 5 * time.Second
)

var (
	errNoUsableKeys = errorf(kindNoKeys, "no usable API keys: add some with `trongrid-proxy keys add`, or check them with `trongrid-proxy keys validate`")

	rateLimitRe = regexp.MustCompile(`(?i)exceed|suspended|rate limit|frequency limit`)
	apiKeyRe    = regexp.MustCompile(`(?i)api ?key`)
	errorRe     = regexp.MustCompile(`^\s*\{\s*"Error"\s*:`)
	suspendedRe = regexp.MustCompile(`suspended for (\d{1,4}) ?s`)
)

// Request is one call to TronGrid. Path may already carry a query string.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// Response is TronGrid's answer, whatever its status.
type Response struct {
	Status      int
	ContentType string
	Body        []byte

	retryAfter string
}

// Err reports an answer that is a refusal. The /wallet endpoints send some of
// them with status 200 and an "Error" field.
func (r *Response) Err() error {
	kind := kindRefused
	switch {
	case r.Status >= 500:
		kind = kindNetwork
	case r.Status >= 300:
	default:
		if !errorRe.Match(r.Body) {
			return nil
		}
	}
	return &Error{Kind: kind, Status: r.Status, Message: r.message()}
}

func (r *Response) message() string {
	const limit = 300
	var body struct {
		Error string `json:"Error"`
	}
	msg := string(bytes.TrimSpace(r.Body))
	if json.Unmarshal(r.Body, &body) == nil && body.Error != "" {
		msg = body.Error
	}
	if len(msg) > limit {
		msg = strings.ToValidUTF8(msg[:limit], "") + "…"
	}
	if msg == "" {
		msg = http.StatusText(r.Status)
	}
	return "TronGrid answered " + strconv.Itoa(r.Status) + ": " + msg
}

// rateLimited: 429 always is one; 403 is used both for that and for real
// refusals, so its text decides.
func (r *Response) rateLimited() bool {
	return r.Status == http.StatusTooManyRequests ||
		r.Status == http.StatusForbidden && rateLimitRe.Match(r.Body)
}

// keyRejected: a 401 that does not name the key may be about the request, and
// must not cost the key.
func (r *Response) keyRejected() bool {
	return r.Status == http.StatusUnauthorized && apiKeyRe.Match(r.Body)
}

func (r *Response) suspension() time.Duration {
	sec := r.retryAfter
	if m := suspendedRe.FindSubmatch(r.Body); m != nil {
		sec = string(m[1])
	}
	if n, err := strconv.Atoi(sec); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return suspension
}

// Client sends requests to TronGrid, each with the next key of the pool.
type Client struct {
	baseURL string
	pool    *pool
	timeout time.Duration
	http    *http.Client
}

func newClient(baseURL string, keys []string, rps int, timeout time.Duration) *Client {
	if rps == 0 {
		rps = defaultRPS
	}
	return &Client{
		baseURL: baseURL,
		pool:    newPool(keys, rps),
		timeout: timeout,
		http: &http.Client{
			Timeout: max(attemptTimeout, timeout/2),
			// The key header would follow a redirect to any host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Do sends the request, moving to another key when TronGrid limits or rejects
// one. An error means there is no answer; a refusal is a Response.
func (c *Client) Do(ctx context.Context, r Request) (*Response, error) {
	target, err := c.target(r)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	for attempt := 1; ; {
		k, err := c.pool.acquire(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errorf(kindRateLimited, "all keys are rate limited, none is free within %s", c.timeout)
			}
			return nil, c.failure(err)
		}

		resp, err := c.send(ctx, r, target, k.value)
		switch {
		case err != nil:
			if ctx.Err() != nil || attempt == attempts || isBroadcast(target) {
				return nil, c.failure(err)
			}
		case resp.keyRejected():
			c.pool.kill(k)
			continue
		case resp.rateLimited():
			c.pool.suspend(k, resp.suspension())
			continue
		case resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden || resp.Status >= 500:
			if attempt == attempts || isBroadcast(target) {
				return resp, nil
			}
		default:
			return resp, nil
		}

		if err := sleep(ctx, retryDelay*time.Duration(attempt)); err != nil {
			return nil, c.failure(err)
		}
		attempt++
	}
}

// failure names the reason there is no answer.
func (c *Client) failure(err error) error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errorf(kindNetwork, "no answer within %s", c.timeout)
	}
	return errorf(kindNetwork, "%s", err)
}

func (c *Client) target(r Request) (string, error) {
	if !strings.HasPrefix(r.Path, "/") {
		return "", errorf(kindUsage, "path must start with /, got %q", r.Path)
	}
	u, err := url.Parse(c.baseURL + r.Path)
	if err != nil {
		return "", errorf(kindUsage, "invalid path %q", r.Path)
	}
	if len(r.Query) > 0 {
		q := u.Query()
		maps.Copy(q, r.Query)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func (c *Client) send(ctx context.Context, r Request, target, key string) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	// Without it TronGrid answers 406 with an empty body instead of an error.
	req.Header.Set("Accept", "application/json")
	if r.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set(keyHeader, key)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &Response{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        body,
		retryAfter:  resp.Header.Get("Retry-After"),
	}, nil
}

// isBroadcast: after a network failure the transaction may already be accepted,
// and a second try would report it as a duplicate.
func isBroadcast(target string) bool {
	return strings.Contains(target, "/broadcast")
}
