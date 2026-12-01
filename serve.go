package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const maxServeBody = 10 << 20

// proxyHandler forwards any request to TronGrid.
func proxyHandler(c *Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, errorf(kindUsage, "only GET and POST are supported"))
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxServeBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, errorf(kindUsage, "read request: %s", err))
			return
		}

		resp, err := c.Do(r.Context(), Request{Method: r.Method, Path: r.URL.RequestURI(), Body: body})
		if err != nil {
			e := asError(err)
			writeError(w, proxyStatus(e.Kind), e)
			return
		}
		if resp.ContentType != "" {
			w.Header().Set("Content-Type", resp.ContentType)
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
	})
}

func proxyStatus(kind string) int {
	switch kind {
	case kindUsage:
		return http.StatusBadRequest
	case kindNoKeys:
		return http.StatusServiceUnavailable
	case kindRateLimited:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

// writeError uses the shape of TronGrid's own errors.
func writeError(w http.ResponseWriter, status int, e *Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, struct {
		Error string `json:"Error"`
		Kind  string `json:"kind"`
	}{e.Message, e.Kind})
}

// serve runs the proxy until ctx is done.
func serve(ctx context.Context, c *Client, addr string, log io.Writer) error {
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(log, "listening on http://%s, forwarding to %s\n", l.Addr(), c.baseURL)

	srv := &http.Server{Handler: proxyHandler(c), ReadHeaderTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()

	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
