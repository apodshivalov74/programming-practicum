package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const reportStream = "benchmark:reports"
const reportGroup = "benchmark-consumers"
const resultPrefix = "benchmark:result:"

func sendReport(ctx context.Context, redisClient *redis.Client, runID string, count int, metrics []metric) error {
	report := struct {
		Count   int      `json:"count"`
		Metrics []metric `json:"metrics"`
	}{Count: count, Metrics: metrics}
	data, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("подготовка отчёта: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := redisClient.XAdd(ctx, &redis.XAddArgs{
		Stream: reportStream,
		Values: map[string]any{"run_id": runID, "result": string(data)},
	}).Err(); err != nil {
		return fmt.Errorf("отправка отчёта в Redis Streams: %w", err)
	}
	fmt.Printf("\nПродюсер отправил отчёт %s в поток %s\n", runID, reportStream)

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	key := resultPrefix + runID
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("ожидание сохранения отчёта %s: %w", runID, ctx.Err())
		case <-ticker.C:
			found, err := redisClient.Exists(ctx, key).Result()
			if err != nil {
				return fmt.Errorf("проверка отчёта в Redis: %w", err)
			}
			if found > 0 {
				fmt.Printf("Результат в Redis: %s\n", key)
				fmt.Printf("Результат в PostgreSQL: benchmark_results, run_id = %s\n", runID)
				return nil
			}
		}
	}
}

func consumeReports(ctx context.Context, redisClient *redis.Client, postgres *pgx.Conn) error {
	if _, err := postgres.Exec(ctx, `CREATE TABLE IF NOT EXISTS benchmark_results (
		run_id text PRIMARY KEY,
		created_at timestamptz NOT NULL DEFAULT now(),
		result jsonb NOT NULL
	)`); err != nil {
		return fmt.Errorf("создание таблицы результатов: %w", err)
	}

	if err := redisClient.XGroupCreateMkStream(ctx, reportStream, reportGroup, "0").Err(); err != nil && !redis.HasErrorPrefix(err, "BUSYGROUP") {
		return fmt.Errorf("создание группы консьюмеров: %w", err)
	}

	readID := "0"
	for {
		streams, err := redisClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    reportGroup,
			Consumer: "results-worker",
			Streams:  []string{reportStream, readID},
			Count:    1,
			Block:    time.Second,
		}).Result()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && err != redis.Nil {
			return fmt.Errorf("чтение отчёта из Redis Streams: %w", err)
		}
		if len(streams) == 0 || len(streams[0].Messages) == 0 {
			readID = ">"
			continue
		}

		message := streams[0].Messages[0]
		runID, hasID := message.Values["run_id"].(string)
		data, hasResult := message.Values["result"].(string)
		if !hasID || !hasResult {
			return fmt.Errorf("в сообщении Redis Streams %s нет ID или отчёта", message.ID)
		}
		if _, err := postgres.Exec(ctx, `INSERT INTO benchmark_results (run_id, result)
			VALUES ($1, $2) ON CONFLICT (run_id) DO UPDATE SET result = EXCLUDED.result`, runID, data); err != nil {
			return fmt.Errorf("сохранение отчёта %s в PostgreSQL: %w", runID, err)
		}
		if err := redisClient.Set(ctx, resultPrefix+runID, data, 0).Err(); err != nil {
			return fmt.Errorf("сохранение отчёта %s в Redis: %w", runID, err)
		}
		if err := redisClient.XAck(ctx, reportStream, reportGroup, message.ID).Err(); err != nil {
			return fmt.Errorf("подтверждение отчёта %s в Redis Streams: %w", runID, err)
		}
		fmt.Printf("Консьюмер сохранил отчёт %s в обеих базах\n", runID)
	}
}
