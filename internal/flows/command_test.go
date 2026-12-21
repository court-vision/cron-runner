package flows

import "testing"

// The backend signs a command the same way (services/flows_client.py `sign`, whose
// test checks this same vector).
func TestSignCommandMatchesTheBackend(t *testing.T) {
	got := SignCommand("test-token", "Pickup", "9", "schedule", []byte(`{"team_id":21}`))
	if want := "v1=03903f207ee5db7781af610ab5a164328a66a9777e9ab93fc6b4ed8c490729b7"; got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}
