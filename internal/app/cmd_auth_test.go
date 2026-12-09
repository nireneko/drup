package app

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nireneko/drup/internal/credentials"
)

func TestRunAuthLifecycle(t *testing.T) {
	tmp := t.TempDir()
	defer credentials.SetConfigDirForTest(func() (string, error) { return tmp, nil })()

	var out, errOut bytes.Buffer

	// Set key via --stdin.
	if err := runAuthWithIO(
		[]string{"set-key", "drup_api", "--stdin"},
		strings.NewReader("my-super-secret-key-1234\n"),
		&out,
		&errOut,
	); err != nil {
		t.Fatalf("set-key --stdin failed: %v", err)
	}
	if strings.Contains(out.String(), "my-super-secret-key-1234") {
		t.Fatalf("raw API key leaked in stdout: %s", out.String())
	}
	if !strings.Contains(out.String(), credentials.DefaultDrupAPIBaseURL) {
		t.Fatalf("expected default base_url in output: %s", out.String())
	}

	// Status masks the key.
	out.Reset()
	if err := runAuthWithIO([]string{"status"}, nil, &out, &errOut); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if strings.Contains(out.String(), "my-super-secret-key-1234") {
		t.Fatalf("raw API key leaked in status: %s", out.String())
	}
	if !strings.Contains(out.String(), "drup_api: key=my-s...1234") {
		t.Fatalf("expected masked key in status, got: %s", out.String())
	}

	// Positional key warns on stderr but succeeds.
	out.Reset()
	errOut.Reset()
	if err := runAuthWithIO([]string{"set-key", "drup_api", "another-secret-5678"}, nil, &out, &errOut); err != nil {
		t.Fatalf("positional set-key failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "shell history") {
		t.Fatalf("expected shell history warning on stderr, got: %s", errOut.String())
	}

	// Remove.
	out.Reset()
	if err := runAuthWithIO([]string{"remove", "drup_api"}, nil, &out, &errOut); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	if !strings.Contains(out.String(), "Removed credentials for drup_api") {
		t.Fatalf("unexpected remove output: %s", out.String())
	}
}
