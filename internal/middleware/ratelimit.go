// Package middleware wires the Limiter into the HTTP stack. The middleware
// itself is strategy-agnostic — swap limiters in main.go and this file does
// not change.
package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// ctxKey is a private type so callers cannot accidentally collide with us.
type ctxKey int

const userIDKey ctxKey = iota

// UserIDFromContext retrieves the resolved user id placed by the middleware.
func UserIDFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(userIDKey).(string)
	return v, ok && v != ""
}

// UserIDExtractor lets callers plug in different conventions — body JSON,
// query string, header — without changing the middleware.
type UserIDExtractor func(*http.Request) (string, error)

// FromJSONBody reads user_id from the JSON request body and restores the
// body so the downstream handler can re-read it. Safe for requests up to
// ~1 MiB; larger payloads should use a streaming decoder.
func FromJSONBody(r *http.Request) (string, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return "", err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewBuffer(raw))

	var body struct {
		UserID string `json:"user_id"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			return "", err
		}
	}
	if body.UserID == "" {
		return "", errors.New("user_id is required in request body")
	}
	return body.UserID, nil
}

// FromQuery reads user_id from the ?user_id= query parameter.
func FromQuery(r *http.Request) (string, error) {
	id := r.URL.Query().Get("user_id")
	if id == "" {
		return "", errors.New("user_id query parameter is required")
	}
	return id, nil
}

// Allower is the minimal surface the middleware needs from the Limiter —
// kept narrow so the middleware is decoupled from any concrete strategy.
type Allower interface {
	Allow(ctx context.Context, key string) (AllowResult, error)
}

// AllowResult mirrors ratelimit.Result but is redeclared here to keep the
// middleware package dependency-free toward ratelimit. main.go bridges them.
type AllowResult struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter int64 // milliseconds
}

// RateLimit returns an HTTP middleware that rejects over-limit calls with 429
// and always emits standard X-RateLimit-* headers.
func RateLimit(limiter Allower, extract UserIDExtractor) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID, err := extract(r)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}

			res, err := limiter.Allow(r.Context(), userID)
			if err != nil {
				writeJSONError(w, http.StatusServiceUnavailable, "rate limiter unavailable: "+err.Error())
				return
			}

			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(max0(res.Remaining)))

			if !res.Allowed {
				retryAfterSec := (res.RetryAfter + 999) / 1000
				if retryAfterSec < 1 {
					retryAfterSec = 1
				}
				w.Header().Set("Retry-After", strconv.FormatInt(retryAfterSec, 10))
				writeJSONError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}

			ctx := context.WithValue(r.Context(), userIDKey, userID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
