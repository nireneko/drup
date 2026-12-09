package app

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/nireneko/drup/internal/credentials"
)

// RunAuth dispatches `drup auth <subcommand> ...`.
func RunAuth(args []string) error {
	return runAuthWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runAuthWithIO(args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: drup auth <set-key|status|remove> ...")
	}
	switch args[0] {
	case "set-key":
		return runAuthSetKey(args[1:], in, out, errOut)
	case "status":
		return runAuthStatus(out)
	case "remove":
		return runAuthRemove(args[1:], out)
	default:
		return fmt.Errorf("unknown auth subcommand %q — usage: drup auth <set-key|status|remove>", args[0])
	}
}

func runAuthSetKey(args []string, in io.Reader, out, errOut io.Writer) error {
	var provider string
	var baseURL string
	var positionalKey string
	var fromStdin bool

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--stdin":
			fromStdin = true
		case arg == "--base-url":
			if i+1 >= len(args) {
				return fmt.Errorf("--base-url requires a value")
			}
			i++
			baseURL = args[i]
		case strings.HasPrefix(arg, "--base-url="):
			baseURL = strings.TrimPrefix(arg, "--base-url=")
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("unknown flag %q", arg)
		case provider == "":
			provider = arg
		case positionalKey == "":
			positionalKey = arg
		default:
			return fmt.Errorf("unexpected argument %q", arg)
		}
	}

	if provider == "" {
		return fmt.Errorf("usage: drup auth set-key <provider> [--base-url <url>] [--stdin]")
	}

	var apiKey string
	switch {
	case fromStdin:
		raw, err := io.ReadAll(io.LimitReader(in, 4096))
		if err != nil {
			return fmt.Errorf("read API key from stdin: %w", err)
		}
		apiKey = strings.TrimSpace(string(raw))
	case positionalKey != "":
		fmt.Fprintln(errOut, "Warning: passing API keys as CLI arguments can expose them in shell history; prefer --stdin or interactive prompt.")
		apiKey = positionalKey
	default:
		var err error
		apiKey, err = readSecretLine(provider, in, errOut)
		if err != nil {
			return err
		}
	}

	if err := credentials.SetKey(provider, apiKey, baseURL); err != nil {
		return err
	}
	cfg, _, err := credentials.Get(provider)
	if err != nil {
		return err
	}
	if cfg.BaseURL != "" {
		fmt.Fprintf(out, "Saved API key for %s (base_url: %s, key: %s)\n", provider, cfg.BaseURL, credentials.MaskKey(cfg.APIKey))
	} else {
		fmt.Fprintf(out, "Saved API key for %s (key: %s)\n", provider, credentials.MaskKey(cfg.APIKey))
	}
	return nil
}

func runAuthStatus(out io.Writer) error {
	path, err := credentials.Path()
	if err != nil {
		return err
	}
	store, err := credentials.Load()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Credentials file: %s\n", path)
	if len(store.Providers) == 0 {
		fmt.Fprintln(out, "No providers configured.")
		return nil
	}
	names := make([]string, 0, len(store.Providers))
	for name := range store.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg, _, _ := credentials.Get(name)
		if cfg.BaseURL != "" {
			fmt.Fprintf(out, "  %s: key=%s base_url=%s\n", name, credentials.MaskKey(cfg.APIKey), cfg.BaseURL)
		} else {
			fmt.Fprintf(out, "  %s: key=%s\n", name, credentials.MaskKey(cfg.APIKey))
		}
	}
	return nil
}

func runAuthRemove(args []string, out io.Writer) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: drup auth remove <provider>")
	}
	removed, err := credentials.Remove(args[0])
	if err != nil {
		return err
	}
	if !removed {
		fmt.Fprintf(out, "No credentials found for %s.\n", args[0])
		return nil
	}
	fmt.Fprintf(out, "Removed credentials for %s.\n", args[0])
	return nil
}

func readSecretLine(provider string, in io.Reader, errOut io.Writer) (string, error) {
	if f, ok := in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && (info.Mode()&os.ModeCharDevice) != 0 {
			fmt.Fprintf(errOut, "API key for %s: ", provider)
			_ = exec.Command("stty", "-echo").Run()
			defer func() {
				_ = exec.Command("stty", "echo").Run()
				fmt.Fprintln(errOut)
			}()
		}
	}
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("read API key: %w", err)
	}
	return strings.TrimSpace(line), nil
}
