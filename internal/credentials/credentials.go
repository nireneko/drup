// Package credentials manages global API credentials in
// ~/.config/drup/credentials.json with restrictive file permissions (0600).
package credentials

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nireneko/drup/internal/atomicfile"
)

const (
	// ProviderDrupAPI is the provider key for drup-api.nireneko.com.
	ProviderDrupAPI = "drup_api"
	// DefaultDrupAPIBaseURL is the default base URL for ProviderDrupAPI.
	DefaultDrupAPIBaseURL = "https://drup-api.nireneko.com"
)

var validProviderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// configDir returns the user's config directory. Package-level var for testability.
var configDir = os.UserConfigDir

// SetConfigDirForTest overrides the config directory resolver for tests.
// Returns a cleanup function that restores the original resolver.
func SetConfigDirForTest(fn func() (string, error)) func() {
	orig := configDir
	configDir = fn
	return func() { configDir = orig }
}

// ProviderConfig holds credentials and optional endpoint configuration for one provider.
type ProviderConfig struct {
	BaseURL string `json:"base_url,omitempty"`
	APIKey  string `json:"api_key,omitempty"`
}

// Store holds all configured provider credentials.
type Store struct {
	Providers map[string]ProviderConfig `json:"providers,omitempty"`
}

// Path returns the resolved path to ~/.config/drup/credentials.json.
func Path() (string, error) {
	base, err := configDir()
	if err != nil {
		return "", fmt.Errorf("resolve config directory: %w", err)
	}
	return filepath.Join(base, "drup", "credentials.json"), nil
}

// Load reads ~/.config/drup/credentials.json. Missing files return an empty Store.
func Load() (*Store, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Store{Providers: map[string]ProviderConfig{}}, nil
		}
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return &Store{Providers: map[string]ProviderConfig{}}, nil
	}
	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse credentials: %w", err)
	}
	if s.Providers == nil {
		s.Providers = map[string]ProviderConfig{}
	}
	return &s, nil
}

// Save writes the credentials store atomically with 0600 permissions.
func Save(s *Store) error {
	if s == nil {
		return fmt.Errorf("credentials store is nil")
	}
	path, err := Path()
	if err != nil {
		return err
	}
	if s.Providers == nil {
		s.Providers = map[string]ProviderConfig{}
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')
	return atomicfile.WithLock(path+".lock", func() error {
		return atomicfile.WriteFile(path, data, 0o600)
	})
}

// SetKey validates and persists an API key (and optional baseURL) for provider.
func SetKey(provider, apiKey, baseURL string) error {
	provider = strings.TrimSpace(provider)
	if !validProviderPattern.MatchString(provider) {
		return fmt.Errorf("invalid provider %q: must match ^[a-z0-9][a-z0-9_-]{0,63}$", provider)
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return fmt.Errorf("api_key must not be empty")
	}
	if strings.ContainsAny(apiKey, "\r\n\x00") {
		return fmt.Errorf("api_key must not contain control characters")
	}
	if baseURL != "" {
		normalized, err := validateBaseURL(baseURL)
		if err != nil {
			return err
		}
		baseURL = normalized
	}

	path, err := Path()
	if err != nil {
		return err
	}
	return atomicfile.WithLock(path+".lock", func() error {
		s, err := loadUnlocked(path)
		if err != nil {
			return err
		}
		existing := s.Providers[provider]
		if baseURL != "" {
			existing.BaseURL = baseURL
		} else if existing.BaseURL == "" && provider == ProviderDrupAPI {
			existing.BaseURL = DefaultDrupAPIBaseURL
		}
		existing.APIKey = apiKey
		s.Providers[provider] = existing
		return saveUnlocked(path, s)
	})
}

// Get returns the ProviderConfig for provider, applying default base_url for known providers.
func Get(provider string) (ProviderConfig, bool, error) {
	s, err := Load()
	if err != nil {
		return ProviderConfig{}, false, err
	}
	cfg, ok := s.Providers[provider]
	if !ok {
		return ProviderConfig{}, false, nil
	}
	if cfg.BaseURL == "" && provider == ProviderDrupAPI {
		cfg.BaseURL = DefaultDrupAPIBaseURL
	}
	return cfg, true, nil
}

// Remove deletes provider from the credentials store. Returns true if it existed.
func Remove(provider string) (bool, error) {
	provider = strings.TrimSpace(provider)
	if !validProviderPattern.MatchString(provider) {
		return false, fmt.Errorf("invalid provider %q", provider)
	}
	path, err := Path()
	if err != nil {
		return false, err
	}
	var removed bool
	err = atomicfile.WithLock(path+".lock", func() error {
		s, err := loadUnlocked(path)
		if err != nil {
			return err
		}
		if _, ok := s.Providers[provider]; !ok {
			return nil
		}
		delete(s.Providers, provider)
		removed = true
		return saveUnlocked(path, s)
	})
	return removed, err
}

// MaskKey returns a redacted representation safe for terminal display.
func MaskKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return "(none)"
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "..." + key[len(key)-4:]
}

func validateBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid base_url %q", raw)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("invalid base_url scheme %q: must be http or https", u.Scheme)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func loadUnlocked(path string) (*Store, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Store{Providers: map[string]ProviderConfig{}}, nil
		}
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return &Store{Providers: map[string]ProviderConfig{}}, nil
	}
	var s Store
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse credentials: %w", err)
	}
	if s.Providers == nil {
		s.Providers = map[string]ProviderConfig{}
	}
	return &s, nil
}

func saveUnlocked(path string, s *Store) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')
	return atomicfile.WriteFile(path, data, 0o600)
}
