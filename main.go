package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	addr := envOr("ADDR", "127.0.0.1:8787")
	dbPath := envOr("DB_PATH", "./data/leaderboard.db")

	store, err := OpenStore(dbPath)
	if err != nil {
		log.Fatalf("[saolei-go] open sqlite store failed: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Printf("[saolei-go] close store error: %v", err)
		}
	}()

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           NewServer(store),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       65 * time.Second,
	}

	go func() {
		log.Printf("[saolei-go] listening on %s (sqlite=%s)", addr, dbPath)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[saolei-go] listen failed: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	log.Println("[saolei-go] graceful shutdown complete")
}
