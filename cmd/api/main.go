// Command api runs the service scheduler REST API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // embed the IANA time zone database so the container needs no OS tzdata

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/httpapi"
	"github.com/hlaing-dev/keyloop-challenge/internal/store/postgres"
)

func main() {
	log := slog.New(httpapi.ContextHandler{Handler: slog.NewJSONHandler(os.Stdout, nil)})
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return err
	}
	cfg.MaxConns = 20
	postgres.Configure(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	migrateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := postgres.Migrate(migrateCtx, pool); err != nil {
		return err
	}

	if os.Getenv("SEED_DEMO_DATA") == "true" {
		if err := postgres.SeedDemoData(migrateCtx, pool); err != nil {
			return fmt.Errorf("seed demo data: %w", err)
		}
		log.Info("demo data loaded")
	}

	store := postgres.New(pool)
	metrics := httpapi.NewMetrics()
	svc := booking.New(store, booking.WithLogger(log), booking.WithMetrics(metrics))

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           httpapi.New(svc, store, log, metrics, httpapi.WithAllowedOrigins(httpapi.ParseAllowedOrigins(os.Getenv("CORS_ALLOWED_ORIGINS")))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
