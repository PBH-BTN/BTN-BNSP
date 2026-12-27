package main

import (
	"flag"
	"os"
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("BNSP_TOKEN", "")
	t.Setenv("BNSP_GENERATED_TOKEN", "generated-for-test")
	load := func(args ...string) (config, error) {
		return loadConfig(flag.NewFlagSet("test", flag.ContinueOnError), args)
	}
	if cfg, err := load(); err != nil || cfg.Token != "generated-for-test" || !cfg.Policy.Enabled || cfg.Port != 6881 {
		t.Fatal("defaults", err)
	}
	if _, err := load("-config", "missing.yml"); err == nil {
		t.Fatal("missing explicit file accepted")
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile("config.yml", []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("enabled: false\nseconds: 30\ntrackers: []\nport: 7000\ntoken: configured-for-test\n")
	cfg, err := load()
	if err != nil || cfg.Policy.Enabled || cfg.Policy.Seconds != 30 || len(cfg.Policy.Trackers) != 0 ||
		cfg.Port != 7000 || cfg.Token != "configured-for-test" || cfg.DB != "torrents.sqlite" {
		t.Fatal("YAML overrides", err)
	}
	t.Setenv("BNSP_TOKEN", "environment-for-test")
	cfg, err = load("-config", "config.yml", "-port", "6881", "-trackers", "udp://example.org:80")
	if err != nil || cfg.Token != "environment-for-test" || cfg.Port != 6881 || len(cfg.Policy.Trackers) != 1 {
		t.Fatal("explicit overrides", err)
	}
	for _, body := range []string{"seconds: 4", "port: 65536", "typo: 10", "seconds: secret-value", "enabled: true\n---\nport: 1"} {
		write(body)
		if _, err := load(); err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatal("invalid configuration not safely rejected")
		}
	}
}
