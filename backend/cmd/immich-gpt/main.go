package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/QuangThuanDinh/immich-gpt/backend/internal/app"
)

func main() {
	if err := run(); err != nil {
		slog.Error("immich-gpt stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 {
		if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
			return healthcheck()
		}
		return errors.New("usage: immich-gpt [healthcheck]")
	}
	config, err := app.LoadConfig()
	if err != nil {
		return err
	}
	logOutput, closeLog, err := app.LogOutput()
	if err != nil {
		return err
	}
	defer closeLog()
	var level slog.Level
	switch strings.ToUpper(config.LogLevel) {
	case "DEBUG":
		level = slog.LevelDebug
	case "WARNING", "WARN":
		level = slog.LevelWarn
	case "ERROR", "CRITICAL":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logOutput, &slog.HandlerOptions{Level: level})))
	db, err := app.OpenDB(config)
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	server := app.NewServer(db, config)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	server.Jobs.Start(ctx)
	var scheduler sync.WaitGroup
	scheduler.Add(1)
	go func() {
		defer scheduler.Done()
		server.StartScheduler(ctx)
	}()
	httpServer := &http.Server{
		Addr:              config.ListenAddress,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	result := make(chan error, 1)
	go func() {
		slog.Info("Go backend listening", "address", config.ListenAddress, "version", config.AppVersion)
		result <- httpServer.ListenAndServe()
	}()
	var serveError error
	select {
	case <-ctx.Done():
	case serveError = <-result:
		if errors.Is(serveError, http.ErrServerClosed) {
			serveError = nil
		}
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	if err := httpServer.Shutdown(shutdown); err != nil {
		slog.Error("HTTP shutdown failed", "error", err)
		if closeErr := httpServer.Close(); closeErr != nil {
			slog.Error("HTTP forced close failed", "error", closeErr)
		}
		serveError = errors.Join(serveError, err)
	}
	if err := server.Jobs.Shutdown(shutdown); err != nil {
		serveError = errors.Join(serveError, err)
	}
	scheduler.Wait()
	server.HTTP.CloseIdleConnections()
	return serveError
}

func healthcheck() error {
	address := os.Getenv("LISTEN_ADDRESS")
	if address == "" {
		address = ":8000"
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	response, err := client.Get("http://" + net.JoinHostPort(host, port) + "/health")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned HTTP %d", response.StatusCode)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	return err
}
