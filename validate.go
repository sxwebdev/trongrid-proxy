package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const (
	validateTimeout     = 20 * time.Second
	validateConcurrency = 5
)

// Key states reported by validation.
const (
	stateValid   = "valid"
	stateInvalid = "invalid" // TronGrid does not know the key
	stateUnknown = "unknown" // no verdict: rate limit, network, another refusal
)

type keyCheck struct {
	Key    string `json:"key"` // masked
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`

	value string
}

// checkKey asks TronGrid for something small with exactly this key. Only a 401
// makes a key invalid: everything else may pass.
func checkKey(ctx context.Context, baseURL, value string, timeout time.Duration) keyCheck {
	res := keyCheck{Key: maskKey(value), value: value, State: stateUnknown}

	c := newClient(baseURL, []string{value}, 0, timeout)
	resp, err := c.Do(ctx, Request{Method: http.MethodGet, Path: "/wallet/getnextmaintenancetime"})
	if err == nil {
		err = resp.Err()
	}
	switch {
	case err == nil:
		res.State = stateValid
	case asError(err).Kind == kindNoKeys || asError(err).Status == http.StatusUnauthorized:
		res.State, res.Detail = stateInvalid, "TronGrid answered 401"
	default:
		res.Detail = err.Error()
	}
	return res
}

// checkKeys checks every key, in order.
func checkKeys(ctx context.Context, baseURL string, keys []string, timeout time.Duration) ([]keyCheck, error) {
	// An endpoint that answers 401 without a key is not TronGrid (a login page,
	// a wrong url); trusting it would delete every key.
	if c := checkKey(ctx, baseURL, "", timeout); c.State == stateInvalid {
		return nil, errorf(kindRefused, "%s answers 401 even without a key: cannot validate keys against it", baseURL)
	}

	results := make([]keyCheck, len(keys))
	var wg sync.WaitGroup
	slots := make(chan struct{}, validateConcurrency)
	for i, value := range keys {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			results[i] = checkKey(ctx, baseURL, value, timeout)
		})
	}
	wg.Wait()
	return results, nil
}
