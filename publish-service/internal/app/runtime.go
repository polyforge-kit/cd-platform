package app

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type RuntimeConfig struct {
	MCPAddr            string
	DataDir            string
	TargetsDir         string
	ArtifactRoots      []string
	MaxPublishDuration time.Duration
}

func LoadRuntimeConfig() (RuntimeConfig, error) {
	config := RuntimeConfig{
		MCPAddr:            envOrDefault("PUBLISH_SERVICE_MCP_ADDR", "127.0.0.1:8911"),
		DataDir:            envOrDefault("PUBLISH_SERVICE_DATA_DIR", "../../.mako/publish-service"),
		TargetsDir:         envOrDefault("PUBLISH_SERVICE_TARGETS_DIR", "./configs"),
		MaxPublishDuration: time.Hour,
	}

	roots := envOrDefault("PUBLISH_SERVICE_ARTIFACT_ROOTS", "../../.mako/build-service/artifacts")
	config.ArtifactRoots = splitPathList(roots)
	if len(config.ArtifactRoots) == 0 {
		return RuntimeConfig{}, fmt.Errorf("PUBLISH_SERVICE_ARTIFACT_ROOTS must contain at least one path")
	}
	if value := os.Getenv("PUBLISH_SERVICE_MAX_PUBLISH_SECONDS"); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds <= 0 {
			return RuntimeConfig{}, fmt.Errorf("PUBLISH_SERVICE_MAX_PUBLISH_SECONDS must be a positive integer")
		}
		config.MaxPublishDuration = time.Duration(seconds) * time.Second
	}
	if err := ValidateLoopbackAddr(config.MCPAddr); err != nil {
		return RuntimeConfig{}, err
	}
	if strings.TrimSpace(config.DataDir) == "" || strings.TrimSpace(config.TargetsDir) == "" {
		return RuntimeConfig{}, fmt.Errorf("data and targets directories must not be empty")
	}
	return config, nil
}

func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("PUBLISH_SERVICE_MCP_ADDR must be a host:port address: %w", err)
	}
	if port == "" {
		return fmt.Errorf("PUBLISH_SERVICE_MCP_ADDR must include a port")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("PUBLISH_SERVICE_MCP_ADDR must bind to a loopback address")
	}
	return nil
}

func ResolveDataDir(dataDir string) (string, error) {
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve data directory: %w", err)
	}
	return absolute, nil
}

func splitPathList(value string) []string {
	var result []string
	for _, item := range filepath.SplitList(value) {
		if strings.TrimSpace(item) == "" {
			continue
		}
		result = append(result, item)
	}
	return result
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
