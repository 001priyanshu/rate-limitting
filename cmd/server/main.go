package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"ratelimit-service/internal/api"
	"ratelimit-service/internal/config"
	"ratelimit-service/internal/migrations"
	"ratelimit-service/internal/queue"
	"ratelimit-service/internal/ratelimit"
	"ratelimit-service/internal/repository"
	"ratelimit-service/internal/service"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	bootCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Postgres
	pool, err := pgxpool.New(bootCtx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(bootCtx); err != nil {
		return err
	}
	if err := migrations.Apply(bootCtx, pool); err != nil {
		return err
	}

	// Redis
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	defer rdb.Close()
	if err := rdb.Ping(bootCtx).Err(); err != nil {
		return err
	}

	// Per-route limiters — strategy + budget picked in code (config/tuning.go).
	writeLimiter, err := ratelimit.NewLimiter(config.RateLimits.Write.Strategy, rdb, config.RateLimits.Write.Config)
	if err != nil {
		return err
	}
	readLimiter, err := ratelimit.NewLimiter(config.RateLimits.Read.Strategy, rdb, config.RateLimits.Read.Config)
	if err != nil {
		return err
	}
	logger.Info("rate limiters ready",
		"write", writeLimiter.Name(), "write_limit", config.RateLimits.Write.Config.Limit,
		"read", readLimiter.Name(), "read_limit", config.RateLimits.Read.Config.Limit,
	)

	// Async writer
	repo := repository.NewPostgresRepository(pool)
	writer := queue.NewAsyncWriter(repo, queue.Options{
		Workers:        config.Tuning.AsyncWorkers,
		QueueSize:      config.Tuning.AsyncQueueSize,
		MaxRetry:       config.Tuning.AsyncMaxRetry,
		EnqueueTimeout: config.Tuning.AsyncEnqueueTimeout,
		Logger:         logger,
	})
	writer.Start()

	// HTTP
	svc := service.New(repo, writer, writeLimiter)
	handler := api.NewHandler(svc, logger)
	router := api.NewRouter(handler, api.Limiters{Write: writeLimiter, Read: readLimiter})

	srv := &http.Server{
		Addr:              ":" + cfg.AppPort,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("http server starting", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-stop:
		logger.Info("shutdown signal received", "signal", sig.String())
	case err := <-serverErr:
		return err
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), config.Tuning.ShutdownTimeout)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http shutdown error", "err", err)
	}
	writer.Stop(config.Tuning.ShutdownTimeout)

	snap := writer.Snapshot()
	logger.Info("writer snapshot at shutdown",
		"enqueued", snap.Enqueued, "written", snap.Written,
		"retried", snap.Retried, "dropped", snap.Dropped, "failed", snap.Failed,
	)
	return nil
}
