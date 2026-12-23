package config

import "testing"

func TestLoadHTTPPortFallsBackToPORT(t *testing.T) {
	t.Setenv("DATA_PLATFORM_URL", "http://data.test")
	t.Setenv("PIPELINE_API_TOKEN", "test-token")

	cases := []struct {
		name, httpPort, port, want string
	}{
		{"default", "", "", "8082"},
		{"Railway PORT", "", "9000", "9000"},
		{"HTTP_PORT wins", "8082", "9000", "8082"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTP_PORT", tc.httpPort)
			t.Setenv("PORT", tc.port)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.HTTPPort != tc.want {
				t.Errorf("HTTPPort = %q, want %q", cfg.HTTPPort, tc.want)
			}
		})
	}
}

// RESTATE_INGRESS_URL moves the game nights to the flows: unset they stay here, and
// one that can't be an address stops the clock rather than leave them to nobody.
func TestLoadRestateIngressURL(t *testing.T) {
	t.Setenv("DATA_PLATFORM_URL", "http://data.test")
	t.Setenv("PIPELINE_API_TOKEN", "test-token")
	for value, ok := range map[string]bool{"": true, "http://restate.railway.internal:8080": true, "restate.railway.internal:8080": false,
		"ftp://restate:8080": false, "restate": false} {
		t.Setenv("RESTATE_INGRESS_URL", value)
		cfg, err := Load()
		if (err == nil) != ok {
			t.Errorf("%q: %v", value, err)
		}
		if err == nil && cfg.RestateIngressURL != value {
			t.Errorf("RestateIngressURL = %q, want %q", cfg.RestateIngressURL, value)
		}
	}
}
