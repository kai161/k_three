package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"unwind/internal/httpapi"
	"unwind/internal/plan"
	"unwind/internal/reply"
	"unwind/internal/store"
	"unwind/internal/upstash"
	"unwind/web"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shared, err := readSharedConfig()
	if err != nil {
		return err
	}
	dailyReplyLimit := shared.dailyReplyLimit
	if err := pingSharedConfig(ctx, shared); err != nil {
		return err
	}

	databaseURL := env("DATABASE_URL", "postgresql:///unwind?host=/tmp")
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return err
	}
	database := store.New(pool)
	if err := database.Migrate(ctx); err != nil {
		return err
	}
	for _, code := range strings.Split(env("ACTIVATION_CODES", "UNWIND-DEMO"), ",") {
		if code = strings.TrimSpace(code); code != "" {
			if err := database.RegisterActivation(ctx, code); err != nil {
				return err
			}
		}
	}

	publicBeta := env("PUBLIC_BETA", "true") == "true"
	aiDailyLimit, err := envInt("AI_DAILY_LIMIT", 100)
	if err != nil {
		return err
	}
	var generator plan.Generator
	if os.Getenv("AI_API_KEY") != "" {
		generator = reply.NewOpenAI(
			env("AI_BASE_URL", "https://api.openai.com/v1"),
			os.Getenv("AI_API_KEY"),
			env("AI_MODEL", "gpt-4o-mini"),
			nil,
		)
		var location *time.Location
		if shared.redis != nil {
			location, err = time.LoadLocation("Asia/Shanghai")
			if err != nil {
				return fmt.Errorf("load shared budget location: %w", err)
			}
		}
		generator = newDailyBudget(generator, aiDailyLimit, shared, location)
	}
	generator = reply.NewSafe(generator)

	var sharedLimiter httpapi.SharedReplyLimiter
	if shared.redis != nil {
		sharedLimiter = httpapi.NewSharedReplyLimiter(shared.redis, dailyReplyLimit, shared.dailyIPReplyLimit, shared.rateLimitSecret)
	}

	address := ":" + env("PORT", "8080")
	server := &http.Server{
		Addr: address,
		Handler: httpapi.NewRouterWithConfig(database, generator, web.Files, os.Getenv("COOKIE_SECURE") == "true", httpapi.Config{
			PublicBeta:      publicBeta,
			DailyReplyLimit: dailyReplyLimit,
			SharedLimiter:   sharedLimiter,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownContext)
	}()
	log.Printf("unwind listening on %s", address)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envInt(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	return strconv.Atoi(value)
}

type sharedConfig struct {
	redis             *upstash.Client
	rateLimitSecret   string
	dailyReplyLimit   int
	dailyIPReplyLimit int
}

func readSharedConfig() (sharedConfig, error) {
	config := sharedConfig{}
	deviceLimit, err := envInt("PUBLIC_DAILY_REPLY_LIMIT", 3)
	if err != nil {
		return config, fmt.Errorf("PUBLIC_DAILY_REPLY_LIMIT must be an integer: %w", err)
	}
	config.dailyReplyLimit = deviceLimit
	ipLimit, err := envInt("PUBLIC_DAILY_IP_REPLY_LIMIT", 20)
	if err != nil {
		return config, fmt.Errorf("PUBLIC_DAILY_IP_REPLY_LIMIT must be an integer: %w", err)
	}
	config.dailyIPReplyLimit = ipLimit

	urlName := "UPSTASH_REDIS_REST_URL"
	tokenName := "UPSTASH_REDIS_REST_TOKEN"
	url := os.Getenv(urlName)
	token := os.Getenv(tokenName)
	if url == "" && token == "" && (os.Getenv("KV_REST_API_URL") != "" || os.Getenv("KV_REST_API_TOKEN") != "") {
		urlName = "KV_REST_API_URL"
		tokenName = "KV_REST_API_TOKEN"
		url = os.Getenv(urlName)
		token = os.Getenv(tokenName)
	}
	secret := os.Getenv("RATE_LIMIT_SECRET")
	requiredValue := strings.TrimSpace(os.Getenv("REQUIRE_SHARED_LIMITS"))
	required := false
	if requiredValue != "" {
		required, err = strconv.ParseBool(requiredValue)
		if err != nil {
			return config, fmt.Errorf("REQUIRE_SHARED_LIMITS must be a boolean: %w", err)
		}
	}
	if !required && url == "" && token == "" && secret == "" {
		return config, nil
	}

	var missing []string
	if url == "" {
		missing = append(missing, urlName)
	}
	if token == "" {
		missing = append(missing, tokenName)
	}
	if secret == "" {
		missing = append(missing, "RATE_LIMIT_SECRET")
	}
	if len(missing) > 0 {
		return sharedConfig{}, fmt.Errorf("shared limits configuration missing: %s", strings.Join(missing, ", "))
	}
	if config.dailyReplyLimit <= 0 {
		return sharedConfig{}, errors.New("PUBLIC_DAILY_REPLY_LIMIT must be positive in shared mode")
	}
	if config.dailyIPReplyLimit <= 0 {
		return sharedConfig{}, errors.New("PUBLIC_DAILY_IP_REPLY_LIMIT must be positive in shared mode")
	}
	config.redis = upstash.New(url, token, nil)
	config.rateLimitSecret = secret
	return config, nil
}

func pingSharedConfig(ctx context.Context, config sharedConfig) error {
	if config.redis == nil {
		return nil
	}
	if err := config.redis.Ping(ctx); err != nil {
		return errors.New("upstash ping failed")
	}
	return nil
}

func newDailyBudget(primary plan.Generator, limit int, config sharedConfig, location *time.Location) plan.Generator {
	if config.redis != nil {
		return reply.NewSharedDailyBudget(primary, config.redis, limit, location, time.Now)
	}
	return reply.NewDailyBudget(primary, limit)
}
