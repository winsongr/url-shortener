package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/winsongr/url-shortener/internal/analytics"
	"github.com/winsongr/url-shortener/internal/bloom"
	localcache "github.com/winsongr/url-shortener/internal/cache/local"
	rediscache "github.com/winsongr/url-shortener/internal/cache/redis"
	"github.com/winsongr/url-shortener/internal/config"
	"github.com/winsongr/url-shortener/internal/handler"
	"github.com/winsongr/url-shortener/internal/middleware"
	pgRepo "github.com/winsongr/url-shortener/internal/repository/postgres"
	"github.com/winsongr/url-shortener/internal/service"
	"github.com/winsongr/url-shortener/internal/shortcode"
)

func main() {
	_ = godotenv.Load()

	log, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to init logger:", err)
		os.Exit(1)
	}
	defer log.Sync()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal("failed to load config", zap.Error(err))
	}

	db, err := pgxpool.New(context.Background(), cfg.PostgresDSN())
	if err != nil {
		log.Fatal("failed to connect to postgres", zap.Error(err))
	}
	defer db.Close()

	redisClient := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	defer redisClient.Close()

	if err := redisClient.Ping(context.Background()).Err(); err != nil {
		log.Warn("redis not reachable on startup, continuing degraded", zap.Error(err))
	}

	snowflake, err := shortcode.NewSnowflake(cfg.WorkerID)
	if err != nil {
		log.Fatal("failed to create snowflake generator", zap.Error(err))
	}

	repo := pgRepo.NewURLRepo(db)
	l1 := localcache.NewLRU(10_000, 30*time.Second)
	l2 := rediscache.NewCache(redisClient)
	bf := bloom.NewFilter(redisClient)
	rec := analytics.NewRecorder(repo, log)

	svc := service.NewURLService(
		repo, l1, l2, bf, rec,
		snowflake,
		cfg.BaseURL,
		cfg.CacheTTLSec,
		cfg.IPHashSecret,
		log,
	)

	warmCtx, warmCancel := context.WithTimeout(context.Background(), 30*time.Second)
	svc.WarmCache(warmCtx, 1000)
	warmCancel()

	rl := middleware.NewRateLimiter(redisClient, cfg.RateLimitRPS, cfg.RateLimitWindowSec, log)

	r := chi.NewRouter()
	r.Use(chimiddleware.RealIP)
	r.Use(chimiddleware.Recoverer)
	r.Use(middleware.Logger(log))
	r.Use(middleware.Metrics)

	r.Get("/health", handler.NewHealthHandler(db, redisClient).ServeHTTP)
	r.Handle("/metrics", promhttp.Handler())

	r.Group(func(r chi.Router) {
		r.Use(rl.Limit)
		r.Post("/api/v1/shorten", handler.NewShortenHandler(svc, log).ServeHTTP)
		r.Get("/{code}", handler.NewRedirectHandler(svc, log).ServeHTTP)
		r.Delete("/api/v1/urls/{code}", handler.NewDeleteHandler(svc, log).ServeHTTP)
		r.Get("/api/v1/stats/{code}", handler.NewStatsHandler(svc, log).ServeHTTP)
	})

	srv := &http.Server{
		Addr:         ":" + cfg.AppPort,
		Handler:      r,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		log.Info("server listening", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("server error", zap.Error(err))
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info("shutting down gracefully")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("server forced to shutdown", zap.Error(err))
	}

	if err := rec.Shutdown(shutdownCtx); err != nil {
		log.Error("analytics recorder shutdown error", zap.Error(err))
	}

	log.Info("server stopped")
}
