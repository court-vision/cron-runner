package flows

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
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
	// step routes, which take Token too, and the pricing engine. Without both addresses
	// this service has no game nights (GameNights). With the data platform's, the runs
	// of the flows' jobs are reported to it.
	DataPlatformURL string
	FeaturesURL     string
	FeaturesToken   string
	// SOURCES_IN_FLOWS: true once the outside sources and what follows from them are the
	// flows' (Source, NewsReader, LateScratch, Team, the calendar's pre-game), which needs
	// the game nights. The clock's variable of that name goes with it, after this one.
	Sources bool
	// LEAGUES_IN_FLOWS: true once our copy of each fantasy league is kept (League). It needs
	// the game nights, whose list of timers the leagues' are on.
	Leagues bool
	// HEARTBEAT_URL: an outside monitor's, pinged once the data platform has the report of a
	// source that was read (reporter.SetHeartbeat). The clock's own is pinged by the jobs it
	// still runs itself.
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
	if cfg.BackendURL == "" || cfg.Token == "" {
		return cfg, fmt.Errorf("BACKEND_INTERNAL_URL and PIPELINE_API_TOKEN are required")
	}
	for name, on := range map[string]*bool{"SOURCES_IN_FLOWS": &cfg.Sources, "LEAGUES_IN_FLOWS": &cfg.Leagues} {
		raw := getenv(name)
		if raw == "" {
			continue
		}
		var err error
		if *on, err = strconv.ParseBool(raw); err != nil {
			return cfg, fmt.Errorf("%s is not true or false: %q", name, raw)
		}
		if *on && !cfg.GameNights() {
			return cfg, fmt.Errorf("%s needs the game nights: DATA_PLATFORM_URL and FEATURES_SERVER_ENDPOINT", name)
		}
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

// GameNights says whether this service runs the game nights (Night, Morning,
// Calendar and Engine): it has the address of each service they call.
func (c Config) GameNights() bool { return c.DataPlatformURL != "" && c.FeaturesURL != "" }

func or(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
