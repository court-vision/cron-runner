package flows

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Config is the flows service's settings, read from the environment.
type Config struct {
	Port       string // PORT (Railway's), else 9080
	BackendURL string // BACKEND_INTERNAL_URL: the backend's step routes
	Token      string // PIPELINE_API_TOKEN: the bearer the step routes take
	AdminURL   string // RESTATE_ADMIN_URL: where to register (unset: don't)
	IngressURL string // RESTATE_INGRESS_URL, else the admin's host on 8080: where to ask for the timers
	SelfURL    string // FLOWS_SELF_URL, else http://{RAILWAY_PRIVATE_DOMAIN}:{Port}
	// RESTATE_IDENTITY_KEYS: Restate's request identity public keys
	// (publickeyv1_..., comma-separated while a key rotates): only requests
	// Restate signed with one of them are served. Required; "off" serves any
	// caller (Unsigned), for a local run only.
	IdentityKeys []string
	Unsigned     bool
	// DATA_PLATFORM_URL, FEATURES_SERVER_ENDPOINT and FEATURES_TOKEN: the data platform's
	// step routes, which take Token too and where the runs of the flows' jobs are
	// reported, and the pricing engine.
	DataPlatformURL string
	FeaturesURL     string
	FeaturesToken   string
	// HEARTBEAT_URL: an outside monitor's, pinged once the data platform has the report of a
	// source that was read (reporter.SetHeartbeat). The clock's own is pinged by live stats.
	HeartbeatURL string
	LogLevel     string
	LogJSON      bool
}

// LoadConfig reads the settings with getenv (os.Getenv in main).
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Port:       or(getenv("PORT"), "9080"),
		BackendURL: getenv("BACKEND_INTERNAL_URL"),
		Token:      getenv("PIPELINE_API_TOKEN"),
		AdminURL:   getenv("RESTATE_ADMIN_URL"),
		SelfURL:    getenv("FLOWS_SELF_URL"),
		LogLevel:   or(getenv("LOG_LEVEL"), "info"),
		LogJSON:    getenv("LOG_JSON") != "false",

		DataPlatformURL: getenv("DATA_PLATFORM_URL"),
		FeaturesURL:     getenv("FEATURES_SERVER_ENDPOINT"),
		FeaturesToken:   getenv("FEATURES_TOKEN"),
		HeartbeatURL:    getenv("HEARTBEAT_URL"),
	}
	keys := strings.TrimSpace(getenv("RESTATE_IDENTITY_KEYS"))
	if strings.EqualFold(keys, "off") {
		cfg.Unsigned = true
	} else {
		for _, key := range strings.Split(keys, ",") {
			if key = strings.TrimSpace(key); key != "" {
				cfg.IdentityKeys = append(cfg.IdentityKeys, key)
			}
		}
	}
	if cfg.SelfURL == "" {
		if host := getenv("RAILWAY_PRIVATE_DOMAIN"); host != "" {
			cfg.SelfURL = "http://" + host + ":" + cfg.Port
		}
	}
	if cfg.IngressURL = getenv("RESTATE_INGRESS_URL"); cfg.IngressURL == "" {
		if u, err := url.Parse(cfg.AdminURL); err == nil && u.Hostname() != "" {
			u.Host = net.JoinHostPort(u.Hostname(), "8080") // one Restate node serves both
			cfg.IngressURL = u.Scheme + "://" + u.Host
		}
	}
	if cfg.BackendURL == "" || cfg.Token == "" || cfg.DataPlatformURL == "" || cfg.FeaturesURL == "" || cfg.FeaturesToken == "" {
		return cfg, fmt.Errorf("BACKEND_INTERNAL_URL, PIPELINE_API_TOKEN, DATA_PLATFORM_URL, FEATURES_SERVER_ENDPOINT and " +
			"FEATURES_TOKEN are all required")
	}
	if len(cfg.IdentityKeys) == 0 && !cfg.Unsigned {
		return cfg, fmt.Errorf("RESTATE_IDENTITY_KEYS is required (Restate's public key, publickeyv1_...; " +
			"off serves unsigned requests, for a local run only)")
	}
	for name, raw := range map[string]string{"BACKEND_INTERNAL_URL": cfg.BackendURL, "RESTATE_ADMIN_URL": cfg.AdminURL,
		"RESTATE_INGRESS_URL": cfg.IngressURL, "FLOWS_SELF_URL": cfg.SelfURL, "DATA_PLATFORM_URL": cfg.DataPlatformURL,
		"FEATURES_SERVER_ENDPOINT": cfg.FeaturesURL} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || u.Scheme == "" || u.Host == "" {
			return cfg, fmt.Errorf("%s is not a URL: %q", name, raw)
		}
	}
	return cfg, nil
}

func or(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
