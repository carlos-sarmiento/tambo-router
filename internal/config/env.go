package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config contains operational settings. Model routes are discovered from Docker labels, not config files.
type Config struct {
	// Parallel is the inference engine's parallel slot capacity
	// (TAMBO_PARALLEL). Zero means the capacity is unknown: Tambo still
	// counts in-flight requests but does not report slot usage.
	Parallel                   int
	Listen                     string
	DockerSocket               string
	BearerToken                string
	Retries                    int
	RetryBackoff               time.Duration
	UpstreamTimeout            time.Duration
	ResyncInterval             time.Duration
	RequestLogging             bool
	RequestLoggingBodies       bool
	RequestLogSensitiveHeaders bool
	RequestLogMaxBodyBytes     int
	MaxRequestBodyBytes        int
	// TrustedProxies (TAMBO_TRUSTED_PROXIES) are the peers whose
	// X-Forwarded-For chain Tambo extends. Empty means Tambo is the edge
	// and replaces client-supplied forwarding headers.
	TrustedProxies []netip.Prefix
}

func FromEnv() (Config, error) {
	cfg := Config{
		Listen:                 getEnv("TAMBO_LISTEN", ":8080"),
		DockerSocket:           getEnv("TAMBO_DOCKER_SOCKET", "/var/run/docker.sock"),
		BearerToken:            os.Getenv("TAMBO_BEARER_TOKEN"),
		Retries:                1,
		RetryBackoff:           150 * time.Millisecond,
		UpstreamTimeout:        600 * time.Second,
		ResyncInterval:         30 * time.Second,
		RequestLogMaxBodyBytes: 16 * 1024,
		MaxRequestBodyBytes:    100 * 1024 * 1024,
	}

	var err error
	if cfg.Retries, err = getInt("TAMBO_RETRIES", cfg.Retries, 0, 10); err != nil {
		return Config{}, err
	}
	if cfg.RequestLogging, err = getBool("TAMBO_REQUEST_LOGGING", cfg.RequestLogging); err != nil {
		return Config{}, err
	}
	if cfg.RequestLoggingBodies, err = getBool("TAMBO_REQUEST_LOG_BODIES", cfg.RequestLoggingBodies); err != nil {
		return Config{}, err
	}
	if cfg.RequestLogSensitiveHeaders, err = getBool("TAMBO_REQUEST_LOG_SENSITIVE_HEADERS", cfg.RequestLogSensitiveHeaders); err != nil {
		return Config{}, err
	}
	if cfg.RequestLogMaxBodyBytes, err = getInt("TAMBO_REQUEST_LOG_MAX_BODY_BYTES", cfg.RequestLogMaxBodyBytes, 0, 10*1024*1024); err != nil {
		return Config{}, err
	}
	if cfg.MaxRequestBodyBytes, err = getInt("TAMBO_MAX_REQUEST_BODY_BYTES", cfg.MaxRequestBodyBytes, 1, 16*1024*1024*1024); err != nil {
		return Config{}, err
	}
	// Empty means unknown capacity: counting continues but no slot usage is reported.
	if cfg.Parallel, err = getInt("TAMBO_PARALLEL", 0, 1, 4096); err != nil {
		return Config{}, err
	}
	if cfg.TrustedProxies, err = getPrefixes("TAMBO_TRUSTED_PROXIES"); err != nil {
		return Config{}, err
	}
	backoffMS, err := getInt("TAMBO_RETRY_BACKOFF_MS", int(cfg.RetryBackoff/time.Millisecond), 0, 60_000)
	if err != nil {
		return Config{}, err
	}
	cfg.RetryBackoff = time.Duration(backoffMS) * time.Millisecond

	upstreamSeconds, err := getInt("TAMBO_UPSTREAM_TIMEOUT_SECONDS", int(cfg.UpstreamTimeout/time.Second), 1, 86_400)
	if err != nil {
		return Config{}, err
	}
	cfg.UpstreamTimeout = time.Duration(upstreamSeconds) * time.Second

	resyncSeconds, err := getInt("TAMBO_RESYNC_SECONDS", int(cfg.ResyncInterval/time.Second), 1, 86_400)
	if err != nil {
		return Config{}, err
	}
	cfg.ResyncInterval = time.Duration(resyncSeconds) * time.Second

	return cfg, nil
}

func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getInt(key string, fallback, min, max int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	if parsed < min || parsed > max {
		return 0, fmt.Errorf("%s must be between %d and %d", key, min, max)
	}
	return parsed, nil
}

// getPrefixes parses a comma-separated list of CIDR prefixes or single IP
// addresses. Any invalid entry is an error so a typo cannot silently
// change who is trusted.
func getPrefixes(key string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, entry := range strings.Split(os.Getenv(key), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("%s: invalid CIDR %q: %w", key, entry, err)
			}
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid IP address %q: %w", key, entry, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

func getBool(key string, fallback bool) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", key, err)
	}
	return parsed, nil
}
