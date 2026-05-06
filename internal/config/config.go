package config

import (
	"fmt"
	"os"
	"strconv"
)

type Config struct {
	AppPort    string
	WorkerID   int64

	PostgresHost     string
	PostgresPort     string
	PostgresDB       string
	PostgresUser     string
	PostgresPassword string
	PostgresMaxConns int32

	RedisAddr     string
	RedisPassword string
	RedisDB       int

	BaseURL             string
	RateLimitRPS        int
	RateLimitWindowSec  int
	CacheTTLSec         int
	IPHashSecret        string
}

func Load() (*Config, error) {
	c := &Config{}

	c.AppPort = envOrDefault("APP_PORT", "8080")
	c.BaseURL = mustEnv("BASE_URL")
	c.IPHashSecret = mustEnv("IP_HASH_SECRET")

	workerID, err := parseInt64Env("WORKER_ID", 1)
	if err != nil {
		return nil, fmt.Errorf("WORKER_ID: %w", err)
	}
	c.WorkerID = workerID

	c.PostgresHost = mustEnv("POSTGRES_HOST")
	c.PostgresPort = envOrDefault("POSTGRES_PORT", "5432")
	c.PostgresDB = mustEnv("POSTGRES_DB")
	c.PostgresUser = mustEnv("POSTGRES_USER")
	c.PostgresPassword = mustEnv("POSTGRES_PASSWORD")

	maxConns, err := parseInt64Env("POSTGRES_MAX_CONNS", 10)
	if err != nil {
		return nil, fmt.Errorf("POSTGRES_MAX_CONNS: %w", err)
	}
	c.PostgresMaxConns = int32(maxConns)

	c.RedisAddr = mustEnv("REDIS_ADDR")
	c.RedisPassword = os.Getenv("REDIS_PASSWORD")

	redisDB, err := parseInt64Env("REDIS_DB", 0)
	if err != nil {
		return nil, fmt.Errorf("REDIS_DB: %w", err)
	}
	c.RedisDB = int(redisDB)

	c.RateLimitRPS, err = intEnv("RATE_LIMIT_RPS", 60)
	if err != nil {
		return nil, fmt.Errorf("RATE_LIMIT_RPS: %w", err)
	}
	c.RateLimitWindowSec, err = intEnv("RATE_LIMIT_WINDOW_SEC", 60)
	if err != nil {
		return nil, fmt.Errorf("RATE_LIMIT_WINDOW_SEC: %w", err)
	}
	c.CacheTTLSec, err = intEnv("CACHE_TTL_SEC", 86400)
	if err != nil {
		return nil, fmt.Errorf("CACHE_TTL_SEC: %w", err)
	}

	return c, nil
}

func (c *Config) PostgresDSN() string {
	return fmt.Sprintf(
		"host=%s port=%s dbname=%s user=%s password=%s sslmode=disable pool_max_conns=%d",
		c.PostgresHost, c.PostgresPort, c.PostgresDB,
		c.PostgresUser, c.PostgresPassword, c.PostgresMaxConns,
	)
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		panic(fmt.Sprintf("required env var %s is not set", key))
	}
	return v
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseInt64Env(key string, fallback int64) (int64, error) {
	s := os.Getenv(key)
	if s == "" {
		return fallback, nil
	}
	return strconv.ParseInt(s, 10, 64)
}

func intEnv(key string, fallback int) (int, error) {
	s := os.Getenv(key)
	if s == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	return v, nil
}
