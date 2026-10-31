package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/app"
	"github.com/xt-line/polyforge-kit/build-service/internal/artifact"
	"github.com/xt-line/polyforge-kit/build-service/internal/build"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/jobstore"
	"github.com/xt-line/polyforge-kit/build-service/internal/mcpfacade"
	"github.com/xt-line/polyforge-kit/build-service/internal/plugins/macoselectron"
	"github.com/xt-line/polyforge-kit/build-service/internal/source"
)

func main() {
	if err := run(); err != nil {
		log.Printf("build-service: %v", err)
		os.Exit(1)
	}
}

func run() error {
	runtimeConfig, err := app.LoadRuntimeConfig()
	if err != nil {
		return err
	}

	registry := buildtarget.NewRegistry()
	if err := registry.Register(macoselectron.New()); err != nil {
		return err
	}
	targets, err := app.LoadTargets(runtimeConfig.TargetsDir, registry)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fetcher := source.New()
	if err := fetcher.CheckPrerequisites(ctx); err != nil {
		return err
	}
	for _, plugin := range registry.All() {
		checker, ok := plugin.(buildtarget.PrerequisiteChecker)
		if !ok {
			continue
		}
		if err := checker.CheckPrerequisites(ctx); err != nil {
			return err
		}
	}

	jobs, err := jobstore.New(runtimeConfig.DataDir + "/jobs")
	if err != nil {
		return err
	}
	interrupted, err := jobs.InterruptRunning(time.Now().UTC())
	if err != nil {
		return err
	}
	for _, jobID := range interrupted {
		log.Printf("marked unfinished job %s as interrupted", jobID)
	}
	artifacts, err := artifact.NewLocalStore(runtimeConfig.DataDir)
	if err != nil {
		return err
	}
	service, err := build.NewService(targets, jobs, fetcher, registry, artifacts, build.Options{
		BuildTimeout: runtimeConfig.MaxBuildDuration,
	})
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              runtimeConfig.MCPAddr,
		Handler:           mcpfacade.New(service),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() {
		log.Printf("MCP listening on http://%s/mcp", runtimeConfig.MCPAddr)
		serverErrors <- server.ListenAndServe()
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case received := <-signals:
		log.Printf("received %s, shutting down", received)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
	}
	return nil
}
