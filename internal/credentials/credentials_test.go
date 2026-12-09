package credentials

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetGetRemoveAndPermissions(t *testing.T) {
	tmp := t.TempDir()
	defer SetConfigDirForTest(func() (string, error) { return tmp, nil })()

	// Missing file returns empty store and Get returns false.
	if _, ok, err := Get(ProviderDrupAPI); err != nil || ok {
		t.Fatalf("expected missing provider, got ok=%v err=%v", ok, err)
	}

	// SetKey defaults base_url for drup_api and writes 0600 file.
	if err := SetKey(ProviderDrupAPI, "secret-token-12345", ""); err != nil {
		t.Fatalf("SetKey failed: %v", err)
	}

	path := filepath.Join(tmp, "drup", "credentials.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat credentials.json: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", mode)
	}

	cfg, ok, err := Get(ProviderDrupAPI)
	if err != nil || !ok {
		t.Fatalf("Get failed: ok=%v err=%v", ok, err)
	}
	if cfg.BaseURL != DefaultDrupAPIBaseURL {
		t.Fatalf("expected default base_url %q, got %q", DefaultDrupAPIBaseURL, cfg.BaseURL)
	}
	if cfg.APIKey != "secret-token-12345" {
		t.Fatalf("unexpected api_key %q", cfg.APIKey)
	}

	// Updating key without base_url preserves custom base_url.
	if err := SetKey(ProviderDrupAPI, "new-secret-99999", "https://staging.example.com/"); err != nil {
		t.Fatalf("SetKey custom url failed: %v", err)
	}
	if err := SetKey(ProviderDrupAPI, "rotated-secret-88888", ""); err != nil {
		t.Fatalf("SetKey rotate failed: %v", err)
	}
	cfg, _, err = Get(ProviderDrupAPI)
	if err != nil {
		t.Fatalf("Get after rotate failed: %v", err)
	}
	if cfg.BaseURL != "https://staging.example.com" || cfg.APIKey != "rotated-secret-88888" {
		t.Fatalf("unexpected config after rotate: %+v", cfg)
	}

	removed, err := Remove(ProviderDrupAPI)
	if err != nil || !removed {
		t.Fatalf("Remove failed: removed=%v err=%v", removed, err)
	}
	if _, ok, err := Get(ProviderDrupAPI); err != nil || ok {
		t.Fatalf("expected removed provider, got ok=%v err=%v", ok, err)
	}
}

func TestValidationAndMasking(t *testing.T) {
	tmp := t.TempDir()
	defer SetConfigDirForTest(func() (string, error) { return tmp, nil })()

	if err := SetKey("Bad Provider!", "key", ""); err == nil {
		t.Fatal("expected invalid provider error")
	}
	if err := SetKey("drup_api", "   ", ""); err == nil {
		t.Fatal("expected empty api_key error")
	}
	if err := SetKey("drup_api", "line1\nline2", ""); err == nil {
		t.Fatal("expected newline in api_key error")
	}
	if err := SetKey("drup_api", "valid-key", "ftp://example.com"); err == nil {
		t.Fatal("expected invalid scheme error")
	}

	if got := MaskKey(""); got != "(none)" {
		t.Fatalf("MaskKey empty = %q", got)
	}
	if got := MaskKey("short"); got != "****" {
		t.Fatalf("MaskKey short = %q", got)
	}
	if got := MaskKey("abcd1234wxyz"); got != "abcd...wxyz" {
		t.Fatalf("MaskKey long = %q", got)
	}
}
