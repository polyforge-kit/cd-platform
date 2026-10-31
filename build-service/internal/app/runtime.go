package app

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type RuntimeConfig struct {
	MCPAddr          string
	DataDir          string
	TargetsDir       string
	MaxBuildDuration time.Duration
}

func LoadRuntimeConfig() (RuntimeConfig, error) {
	config := RuntimeConfig{
		MCPAddr:          envOrDefault("BUILD_SERVICE_MCP_ADDR", "127.0.0.1:8910"),
		DataDir:          envOrDefault("BUILD_SERVICE_DATA_DIR", "../../.mako/build-service"),
		TargetsDir:       envOrDefault("BUILD_SERVICE_TARGETS_DIR", "./configs"),
		MaxBuildDuration: 30 * time.Minute,
	}
	if value := os.Getenv("BUILD_SERVICE_MAX_BUILD_SECONDS"); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds <= 0 {
			return RuntimeConfig{}, fmt.Errorf("BUILD_SERVICE_MAX_BUILD_SECONDS must be a positive integer")
		}
		config.MaxBuildDuration = time.Duration(seconds) * time.Second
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
		return fmt.Errorf("BUILD_SERVICE_MCP_ADDR must be a host:port address: %w", err)
	}
	if port == "" {
		return fmt.Errorf("BUILD_SERVICE_MCP_ADDR must include a port")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("BUILD_SERVICE_MCP_ADDR must bind to a loopback address")
	}
	return nil
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
