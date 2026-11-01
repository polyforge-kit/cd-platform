package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/app"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/artifact"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/jobstore"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/mcpfacade"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/plugins/macosdeveloper"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publish"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/sourceartifact"
)

func main() {
	if err := run(); err != nil {
		log.Printf("publish-service: %v", err)
		os.Exit(1)
	}
}

func run() error {
	runtimeConfig, err := app.LoadRuntimeConfig()
	if err != nil {
		return err
	}

	registry := publishtarget.NewRegistry()
	if err := registry.Register(macosdeveloper.New()); err != nil {
		return err
	}
	targets, err := app.LoadTargets(runtimeConfig.TargetsDir, registry)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, plugin := range registry.All() {
		checker, ok := plugin.(publishtarget.PrerequisiteChecker)
		if !ok {
			continue
		}
		if err := checker.CheckPrerequisites(ctx); err != nil {
			return err
		}
	}

	jobs, err := jobstore.New(filepath.Join(runtimeConfig.DataDir, "jobs"))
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

	source, err := sourceartifact.New(runtimeConfig.ArtifactRoots)
	if err != nil {
		return err
	}
	artifacts, err := artifact.NewLocalStore(runtimeConfig.DataDir)
	if err != nil {
		return err
	}
	service, err := publish.New(targets, jobs, source, registry, artifacts, publish.Options{
		PublishTimeout: runtimeConfig.MaxPublishDuration,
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

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waitCancel()
	if err := service.Wait(waitCtx); err != nil {
		log.Printf("publish shutdown wait: %v", err)
	}
	return nil
}
