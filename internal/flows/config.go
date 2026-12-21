package flows

import (
	"fmt"
	"net/url"
	"strings"
)

// Config is the flows service's settings, read from the environment.
type Config struct {
	Port       string // PORT (Railway's), else 9080
	BackendURL string // BACKEND_INTERNAL_URL: the backend's step routes
	Token      string // PIPELINE_API_TOKEN: the bearer the step routes take
	AdminURL   string // RESTATE_ADMIN_URL: where to register (unset: don't)
	SelfURL    string // FLOWS_SELF_URL, else http://{RAILWAY_PRIVATE_DOMAIN}:{Port}
	// RESTATE_IDENTITY_KEYS: Restate's request identity public keys
	// (publickeyv1_..., comma-separated while a key rotates): only requests
	// Restate signed with one of them are served. Required; "off" serves any
	// caller (Unsigned), for a local run only.
	IdentityKeys []string
	Unsigned     bool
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
	if cfg.BackendURL == "" || cfg.Token == "" {
		return cfg, fmt.Errorf("BACKEND_INTERNAL_URL and PIPELINE_API_TOKEN are required")
	}
	if len(cfg.IdentityKeys) == 0 && !cfg.Unsigned {
		return cfg, fmt.Errorf("RESTATE_IDENTITY_KEYS is required (Restate's public key, publickeyv1_...; " +
			"off serves unsigned requests, for a local run only)")
	}
	for name, raw := range map[string]string{"BACKEND_INTERNAL_URL": cfg.BackendURL, "RESTATE_ADMIN_URL": cfg.AdminURL, "FLOWS_SELF_URL": cfg.SelfURL} {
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
