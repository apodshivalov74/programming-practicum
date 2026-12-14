package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

type metric struct {
	Operation    string  `json:"operation"`
	TotalMS      float64 `json:"total_ms"`
	AverageUS    float64 `json:"average_us"`
	OpsPerSecond float64 `json:"ops_per_second"`
}

func main() {
	count := flag.Int("n", 10_000, "число записей для каждой базы")
	flag.Parse()
	if *count < 1 {
		log.Fatal("-n должно быть больше нуля")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *count); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, count int) error {
	redisAddr := os.Getenv("REDIS")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:16379"
	}
	postgresURL := os.Getenv("POSTGRES")
	if postgresURL == "" {
		postgresURL = "postgres://postgres:bench@127.0.0.1:15433/bench?sslmode=disable"
	}

	redisClient := redis.NewClient(&redis.Options{Addr: redisAddr, MaxRetries: -1})
	defer redisClient.Close()

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := redisClient.Ping(connectCtx).Err(); err != nil {
		return fmt.Errorf("подключение к Redis (%s): %w", redisAddr, err)
	}
	postgres, err := pgx.Connect(connectCtx, postgresURL)
	if err != nil {
		return fmt.Errorf("подключение к PostgreSQL: %w", err)
	}
	defer postgres.Close(context.Background())
	cancel()

	runID := rand.Text()
	table := pgx.Identifier{"redis_bench_" + runID}.Sanitize()
	if _, err := postgres.Exec(ctx, "CREATE TABLE "+table+" (key text PRIMARY KEY, value text NOT NULL)"); err != nil {
		return fmt.Errorf("создание таблицы для замера: %w", err)
	}

	keys, values := make([]string, count), make([]string, count)
	valueSuffix := strings.Repeat("x", 90)
	for i := range keys {
		keys[i] = fmt.Sprintf("redis-bench:%s:%d", runID, i)
		values[i] = fmt.Sprintf("%010d%s", i, valueSuffix)
	}
	defer cleanup(redisClient, postgres, table, keys)

	fmt.Printf("Записей на базу: %d | Значение: %d байт\n\n", count, len(values[0]))

	start := time.Now()
	for i, key := range keys {
		if err := redisClient.Set(ctx, key, values[i], 0).Err(); err != nil {
			return fmt.Errorf("запись в Redis: %w", err)
		}
	}
	redisWrite := printTime("Запись в Redis", time.Since(start), count)

	start = time.Now()
	for i, key := range keys {
		value, err := redisClient.Get(ctx, key).Result()
		if err != nil {
			return fmt.Errorf("чтение из Redis: %w", err)
		}
		if value != values[i] {
			return fmt.Errorf("Redis вернул неверное значение для ключа %s", key)
		}
	}
	redisRead := printTime("Чтение из Redis", time.Since(start), count)

	insert := "INSERT INTO " + table + " (key, value) VALUES ($1, $2)"
	start = time.Now()
	for i, key := range keys {
		if _, err := postgres.Exec(ctx, insert, key, values[i]); err != nil {
			return fmt.Errorf("запись в PostgreSQL: %w", err)
		}
	}
	postgresWrite := printTime("Запись в PostgreSQL", time.Since(start), count)

	selectValue := "SELECT value FROM " + table + " WHERE key = $1"
	start = time.Now()
	for i, key := range keys {
		var value string
		if err := postgres.QueryRow(ctx, selectValue, key).Scan(&value); err != nil {
			return fmt.Errorf("чтение из PostgreSQL: %w", err)
		}
		if value != values[i] {
			return fmt.Errorf("PostgreSQL вернул неверное значение для ключа %s", key)
		}
	}
	postgresRead := printTime("Чтение из PostgreSQL", time.Since(start), count)

	metrics := []metric{redisWrite, redisRead, postgresWrite, postgresRead}
	return saveResults(ctx, redisClient, postgres, runID, count, metrics)
}

func printTime(name string, elapsed time.Duration, count int) metric {
	seconds := elapsed.Seconds()
	result := metric{
		Operation:    name,
		TotalMS:      seconds * 1000,
		AverageUS:    seconds * 1_000_000 / float64(count),
		OpsPerSecond: float64(count) / seconds,
	}
	fmt.Printf("%s — всего %.2f мс, в среднем %.2f мкс, %.0f запросов/с\n",
		result.Operation, result.TotalMS, result.AverageUS, result.OpsPerSecond)
	return result
}

func saveResults(ctx context.Context, redisClient *redis.Client, postgres *pgx.Conn, runID string, count int, metrics []metric) error {
	report := struct {
		Count   int      `json:"count"`
		Metrics []metric `json:"metrics"`
	}{Count: count, Metrics: metrics}
	data, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("подготовка отчёта: %w", err)
	}

	_, err = postgres.Exec(ctx, `CREATE TABLE IF NOT EXISTS benchmark_results (
		run_id text PRIMARY KEY,
		created_at timestamptz NOT NULL DEFAULT now(),
		result jsonb NOT NULL
	)`)
	if err != nil {
		return fmt.Errorf("создание таблицы результатов: %w", err)
	}
	_, err = postgres.Exec(ctx, "INSERT INTO benchmark_results (run_id, result) VALUES ($1, $2)", runID, data)
	if err != nil {
		return fmt.Errorf("сохранение результата в PostgreSQL: %w", err)
	}

	key := "benchmark:result:" + runID
	if err := redisClient.Set(ctx, key, data, 0).Err(); err != nil {
		return fmt.Errorf("сохранение результата %s в Redis (в PostgreSQL результат записан): %w", runID, err)
	}

	fmt.Printf("\nРезультат в Redis: %s\n", key)
	fmt.Printf("Результат в PostgreSQL: benchmark_results, run_id = %s\n", runID)
	return nil
}

func cleanup(redisClient *redis.Client, postgres *pgx.Conn, table string, keys []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := postgres.Exec(ctx, "DROP TABLE "+table); err != nil {
		log.Printf("не удалось удалить таблицу замера: %v", err)
	}
	if err := redisClient.Del(ctx, keys...).Err(); err != nil {
		log.Printf("не удалось удалить ключи замера: %v", err)
	}
}
