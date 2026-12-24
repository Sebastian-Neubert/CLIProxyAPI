package config

import "testing"

func TestExpiringResetsAutoUsed(t *testing.T) {
	for raw, want := range map[string]bool{
		"routing: {}\n": true,
		"routing:\n  auto-use-expiring-resets: true\n":  true,
		"routing:\n  auto-use-expiring-resets: false\n": false,
	} {
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatalf("ParseConfigBytes(%q): %v", raw, errParse)
		}
		if got := cfg.ExpiringResetsAutoUsed(); got != want {
			t.Errorf("%q: ExpiringResetsAutoUsed() = %v, want %v", raw, got, want)
		}
	}
	if !(*Config)(nil).ExpiringResetsAutoUsed() {
		t.Error("the default is off without a config")
	}
}
