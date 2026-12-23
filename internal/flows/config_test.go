package flows

import (
	"maps"
	"testing"
)

// env is the environment a service has: what each needs, with the changes given ("":
// unset).
func env(changes map[string]string) func(string) string {
	set := map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t", "DATA_PLATFORM_URL": "http://data-platform:8001",
		"FEATURES_SERVER_ENDPOINT": "http://features:8080", "FEATURES_TOKEN": "f", "RESTATE_IDENTITY_KEYS": "off"}
	maps.Copy(set, changes)
	return func(k string) string { return set[k] }
}

func TestConfigDefaultsAndRailwaysAddress(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{"RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal",
		"SOURCES_IN_FLOWS": "yes please"})) // an older build's, ignored
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "9080" || cfg.SelfURL != "http://flows.railway.internal:9080" || cfg.AdminURL != "" || !cfg.LogJSON ||
		cfg.BackendURL != "http://b:1" || cfg.DataPlatformURL != "http://data-platform:8001" || cfg.FeaturesURL != "http://features:8080" ||
		cfg.Token != "t" || cfg.FeaturesToken != "f" {
		t.Fatalf("%+v", cfg)
	}
	cfg, _ = LoadConfig(env(map[string]string{"PORT": "7000", "RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal", "FLOWS_SELF_URL": "http://127.0.0.1:7000"}))
	if cfg.SelfURL != "http://127.0.0.1:7000" {
		t.Fatalf("FLOWS_SELF_URL should win: %+v", cfg)
	}
}

// Without any one of the services its steps call, this one would leave work to nobody.
func TestConfigNeedsEveryServiceItCalls(t *testing.T) {
	for _, name := range []string{"BACKEND_INTERNAL_URL", "PIPELINE_API_TOKEN", "DATA_PLATFORM_URL", "FEATURES_SERVER_ENDPOINT", "FEATURES_TOKEN"} {
		if _, err := LoadConfig(env(map[string]string{name: ""})); err == nil {
			t.Errorf("accepted without %s", name)
		}
	}
	for _, name := range []string{"BACKEND_INTERNAL_URL", "DATA_PLATFORM_URL", "FEATURES_SERVER_ENDPOINT", "RESTATE_ADMIN_URL"} {
		if _, err := LoadConfig(env(map[string]string{name: "host:8080"})); err == nil {
			t.Errorf("%s without a scheme accepted", name)
		}
	}
}

func TestConfigIdentityKeys(t *testing.T) {
	for _, unset := range []string{"", " , "} {
		if _, err := LoadConfig(env(map[string]string{"RESTATE_IDENTITY_KEYS": unset})); err == nil {
			t.Fatalf("no keys (%q) accepted: flows would serve any caller", unset)
		}
	}
	cfg, err := LoadConfig(env(map[string]string{"RESTATE_IDENTITY_KEYS": " publickeyv1_a, ,publickeyv1_b "}))
	if err != nil || cfg.Unsigned || len(cfg.IdentityKeys) != 2 || cfg.IdentityKeys[0] != "publickeyv1_a" ||
		cfg.IdentityKeys[1] != "publickeyv1_b" {
		t.Fatalf("keys = %q, unsigned %v, %v", cfg.IdentityKeys, cfg.Unsigned, err)
	}
	cfg, err = LoadConfig(env(nil))
	if err != nil || !cfg.Unsigned || cfg.IdentityKeys != nil {
		t.Fatalf("off = %q, unsigned %v, %v", cfg.IdentityKeys, cfg.Unsigned, err)
	}
}

// One Restate node serves its admin API and its ingress, so the ingress needs no
// setting of its own.
func TestTheIngressIsTheAdminsHost(t *testing.T) {
	for _, c := range []struct{ admin, ingress, want string }{
		{"", "", ""},
		{"http://restate.railway.internal:9070", "", "http://restate.railway.internal:8080"},
		{"http://restate.railway.internal:9070", "http://127.0.0.1:18080", "http://127.0.0.1:18080"}, // its own setting wins
	} {
		cfg, err := LoadConfig(env(map[string]string{"RESTATE_ADMIN_URL": c.admin, "RESTATE_INGRESS_URL": c.ingress}))
		if err != nil || cfg.IngressURL != c.want {
			t.Errorf("%+v: %q, %v", c, cfg.IngressURL, err)
		}
	}
}
