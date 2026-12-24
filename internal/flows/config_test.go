package flows

import "testing"

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigDefaultsAndRailwaysAddress(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{
		"BACKEND_INTERNAL_URL": "http://backend.railway.internal:8080", "PIPELINE_API_TOKEN": "t",
		"RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal", "RESTATE_IDENTITY_KEYS": "publickeyv1_a",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "9080" || cfg.SelfURL != "http://flows.railway.internal:9080" || cfg.AdminURL != "" || !cfg.LogJSON {
		t.Fatalf("%+v", cfg)
	}
	cfg, _ = LoadConfig(env(map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t",
		"RESTATE_IDENTITY_KEYS": "publickeyv1_a", "PORT": "7000", "RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal", "FLOWS_SELF_URL": "http://127.0.0.1:7000"}))
	if cfg.SelfURL != "http://127.0.0.1:7000" {
		t.Fatalf("FLOWS_SELF_URL should win: %+v", cfg)
	}
}

func TestConfigNeedsTheBackendAndReadableURLs(t *testing.T) {
	if _, err := LoadConfig(env(map[string]string{"PIPELINE_API_TOKEN": "t", "RESTATE_IDENTITY_KEYS": "off"})); err == nil {
		t.Fatal("no backend accepted")
	}
	if _, err := LoadConfig(env(map[string]string{"BACKEND_INTERNAL_URL": "backend:8080", "PIPELINE_API_TOKEN": "t",
		"RESTATE_IDENTITY_KEYS": "off"})); err == nil {
		t.Fatal("a URL without a scheme accepted")
	}
}

func TestConfigIdentityKeys(t *testing.T) {
	base := map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t"}
	for _, unset := range []string{"", " , "} {
		base["RESTATE_IDENTITY_KEYS"] = unset
		if _, err := LoadConfig(env(base)); err == nil {
			t.Fatalf("no keys (%q) accepted: flows would serve any caller", unset)
		}
	}
	base["RESTATE_IDENTITY_KEYS"] = " publickeyv1_a, ,publickeyv1_b "
	cfg, err := LoadConfig(env(base))
	if err != nil || cfg.Unsigned || len(cfg.IdentityKeys) != 2 || cfg.IdentityKeys[0] != "publickeyv1_a" ||
		cfg.IdentityKeys[1] != "publickeyv1_b" {
		t.Fatalf("keys = %q, unsigned %v, %v", cfg.IdentityKeys, cfg.Unsigned, err)
	}
	base["RESTATE_IDENTITY_KEYS"] = "off"
	cfg, err = LoadConfig(env(base))
	if err != nil || !cfg.Unsigned || cfg.IdentityKeys != nil {
		t.Fatalf("off = %q, unsigned %v, %v", cfg.IdentityKeys, cfg.Unsigned, err)
	}
}

// One Restate node serves its admin API and its ingress, so the ingress needs no
// setting of its own.
func TestTheIngressIsTheAdminsHost(t *testing.T) {
	base := map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t", "RESTATE_IDENTITY_KEYS": "off"}
	if cfg, err := LoadConfig(env(base)); err != nil || cfg.IngressURL != "" {
		t.Fatalf("with no admin: %q, %v", cfg.IngressURL, err)
	}
	base["RESTATE_ADMIN_URL"] = "http://restate.railway.internal:9070"
	if cfg, err := LoadConfig(env(base)); err != nil || cfg.IngressURL != "http://restate.railway.internal:8080" {
		t.Fatalf("from the admin's: %q, %v", cfg.IngressURL, err)
	}
	base["RESTATE_INGRESS_URL"] = "http://127.0.0.1:18080"
	if cfg, err := LoadConfig(env(base)); err != nil || cfg.IngressURL != "http://127.0.0.1:18080" {
		t.Fatalf("its own setting wins: %q, %v", cfg.IngressURL, err)
	}
}

// The game nights need two more addresses, which a deploy may come before.
func TestConfigGameNights(t *testing.T) {
	base := map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t", "RESTATE_IDENTITY_KEYS": "off"}
	if cfg, err := LoadConfig(env(base)); err != nil || cfg.GameNights() {
		t.Fatalf("without them: %+v, %v", cfg, err)
	}
	base["DATA_PLATFORM_URL"] = "http://data-platform:8001"
	if cfg, err := LoadConfig(env(base)); err != nil || cfg.GameNights() {
		t.Fatalf("with the data platform's alone: %+v, %v", cfg, err)
	}
	base["FEATURES_SERVER_ENDPOINT"], base["FEATURES_TOKEN"] = "http://features:8080", "f"
	cfg, err := LoadConfig(env(base))
	if err != nil || !cfg.GameNights() || cfg.DataPlatformURL != "http://data-platform:8001" || cfg.FeaturesURL != "http://features:8080" ||
		cfg.FeaturesToken != "f" {
		t.Fatalf("with both: %+v, %v", cfg, err)
	}
	if cfg.Sources {
		t.Fatal("the sources are here without being asked for")
	}
	for _, name := range []string{"DATA_PLATFORM_URL", "FEATURES_SERVER_ENDPOINT"} {
		was := base[name]
		base[name] = "features:8080"
		if _, err := LoadConfig(env(base)); err == nil {
			t.Fatalf("%s without a scheme accepted", name)
		}
		base[name] = was
	}
}

// The sources and the leagues come with the game nights or not at all: a service that starts
// without what they need would leave the sources to nobody once the clock has let go of them.
func TestConfigSwitches(t *testing.T) {
	for name, on := range map[string]func(Config) bool{"SOURCES_IN_FLOWS": func(c Config) bool { return c.Sources },
		"LEAGUES_IN_FLOWS": func(c Config) bool { return c.Leagues }} {
		base := map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t", "RESTATE_IDENTITY_KEYS": "off", name: "true"}
		if _, err := LoadConfig(env(base)); err == nil {
			t.Fatalf("%s accepted without the game nights", name)
		}
		base["DATA_PLATFORM_URL"], base["FEATURES_SERVER_ENDPOINT"] = "http://data-platform:8001", "http://features:8080"
		for raw, want := range map[string]bool{"true": true, "1": true, "false": false, "": false} {
			base[name] = raw
			if cfg, err := LoadConfig(env(base)); err != nil || on(cfg) != want || cfg.Sources && cfg.Leagues {
				t.Fatalf("%s=%q: %+v, %v", name, raw, cfg, err)
			}
		}
		base[name] = "yes please"
		if _, err := LoadConfig(env(base)); err == nil {
			t.Fatalf("%s: neither true nor false accepted", name)
		}
	}
}
