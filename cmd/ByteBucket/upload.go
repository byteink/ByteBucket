package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"ByteBucket/internal/middleware"
	"ByteBucket/internal/storage"
)

func startStorage(ctx context.Context) error {
	if err := middleware.ConfigureCapacity(); err != nil {
		return err
	}
	hours, err := storage.PositiveLimit("MULTIPART_TTL_HOURS", 168)
	if err != nil {
		return err
	}
	if hours > uint64((1<<63-1)/time.Hour) {
		return errors.New("MULTIPART_TTL_HOURS too large")
	}
	if err := storage.RecoverObjects(); err != nil {
		return err
	}
	ttl := time.Duration(hours) * time.Hour
	if err := sweepUploads(time.Now(), ttl); err != nil {
		return err
	}
	pending, err := storage.CountPendingUploads()
	if err != nil {
		return err
	}
	middleware.MultipartUploadsInProgress.Set(float64(pending))
	go maintainUploads(ctx, ttl)
	return nil
}

func maintainUploads(ctx context.Context, ttl time.Duration) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := sweepUploads(now, ttl); err != nil {
				slog.Error("multipart cleanup failed", "error", err)
			}
		}
	}
}

func sweepUploads(now time.Time, ttl time.Duration) error {
	expired, err := storage.ExpireMultipartUploads(now.Add(-ttl))
	if expired > 0 {
		middleware.MultipartUploadsInProgress.Sub(float64(expired))
		slog.Info("expired idle multipart uploads", "count", expired)
	}
	return err
}
