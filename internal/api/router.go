package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"ratelimit-service/internal/middleware"
	"ratelimit-service/internal/ratelimit"
)

// Limiters bundles one limiter per route group. Each route picks the shape
// that fits its workload — they share nothing but the Limiter interface.
type Limiters struct {
	Write ratelimit.Limiter // POST /request
	Read  ratelimit.Limiter // GET  /stats
}

// limiterAdapter bridges ratelimit.Limiter to middleware.Allower, keeping the
// middleware package free of any ratelimit import.
type limiterAdapter struct{ l ratelimit.Limiter }

func (a limiterAdapter) Allow(ctx context.Context, key string) (middleware.AllowResult, error) {
	r, err := a.l.Allow(ctx, key)
	if err != nil {
		return middleware.AllowResult{}, err
	}
	return middleware.AllowResult{
		Allowed:    r.Allowed,
		Limit:      r.Limit,
		Remaining:  r.Remaining,
		RetryAfter: r.RetryAfter.Milliseconds(),
	}, nil
}

func NewRouter(h *Handler, lim Limiters) http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)
	r.Use(chimw.Timeout(10 * time.Second))

	r.Get("/healthz", h.Health)

	r.With(middleware.RateLimit(limiterAdapter{l: lim.Write}, middleware.FromJSONBody)).
		Post("/request", h.Submit)

	r.With(middleware.RateLimit(limiterAdapter{l: lim.Read}, middleware.FromQuery)).
		Get("/stats", h.Stats)

	return r
}
