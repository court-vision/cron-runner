package flows

import "testing"

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigDefaultsAndRailwaysAddress(t *testing.T) {
	cfg, err := LoadConfig(env(map[string]string{
		"BACKEND_INTERNAL_URL": "http://backend.railway.internal:8080", "PIPELINE_API_TOKEN": "t",
		"RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "9080" || cfg.SelfURL != "http://flows.railway.internal:9080" || cfg.AdminURL != "" || !cfg.LogJSON {
		t.Fatalf("%+v", cfg)
	}
	cfg, _ = LoadConfig(env(map[string]string{"BACKEND_INTERNAL_URL": "http://b:1", "PIPELINE_API_TOKEN": "t",
		"PORT": "7000", "RAILWAY_PRIVATE_DOMAIN": "flows.railway.internal", "FLOWS_SELF_URL": "http://127.0.0.1:7000"}))
	if cfg.SelfURL != "http://127.0.0.1:7000" {
		t.Fatalf("FLOWS_SELF_URL should win: %+v", cfg)
	}
}

func TestConfigNeedsTheBackendAndReadableURLs(t *testing.T) {
	if _, err := LoadConfig(env(map[string]string{"PIPELINE_API_TOKEN": "t"})); err == nil {
		t.Fatal("no backend accepted")
	}
	if _, err := LoadConfig(env(map[string]string{"BACKEND_INTERNAL_URL": "backend:8080", "PIPELINE_API_TOKEN": "t"})); err == nil {
		t.Fatal("a URL without a scheme accepted")
	}
}
