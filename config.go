package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type config struct {
	Port   int
	Web    string
	DB     string
	Token  string
	Policy policy `yaml:",inline"`
}

func loadConfig(flags *flag.FlagSet, args []string) (config, error) {
	cfg := config{Port: 6881, Web: "127.0.0.1:8080", DB: "torrents.sqlite",
		Policy: policy{true, []string{"udp://tracker.opentrackr.org:1337/announce"}, 10}}
	file := flags.String("config", "", "YAML file (default config.yml if present)")
	port := flags.Int("port", cfg.Port, "TCP peer and UDP DHT port")
	web := flags.String("web", cfg.Web, "dashboard and collection listener")
	db := flags.String("db", cfg.DB, "local SQLite file")
	trackers := flags.String("trackers", strings.Join(cfg.Policy.Trackers, ","), "comma-separated tracker URLs")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	path := *file
	if path == "" {
		path = "config.yml"
	}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		dec := yaml.NewDecoder(f)
		dec.KnownFields(true)
		// YAML errors may contain the node token. Do not log raw values.
		if dec.Decode(&cfg) != nil || dec.Decode(new(config)) != io.EOF {
			return cfg, errors.New("invalid YAML in " + path + ": check field names, types and indentation")
		}
	} else if *file != "" || !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			cfg.Port = *port
		case "web":
			cfg.Web = *web
		case "db":
			cfg.DB = *db
		case "trackers":
			cfg.Policy.Trackers = nil
			if *trackers != "" {
				cfg.Policy.Trackers = strings.Split(*trackers, ",")
			}
		}
	})
	if token := os.Getenv("BNSP_TOKEN"); token != "" {
		cfg.Token = token
	} else if cfg.Token == "" {
		cfg.Token = os.Getenv("BNSP_GENERATED_TOKEN")
	}
	if !regexp.MustCompile(`^[!-~]{16,256}$`).MatchString(cfg.Token) {
		return cfg, errors.New("set BNSP_TOKEN or token (16-256 printable ASCII characters, no spaces)")
	}
	if cfg.Port < 1 || cfg.Port > 65535 || cfg.DB == "" || cfg.Web == "" {
		return cfg, errors.New("set a valid port (1-65535), web address and db path")
	}
	if cfg.Policy.Seconds < 5 || cfg.Policy.Seconds > 3600 || len(cfg.Policy.Trackers) > 8 {
		return cfg, errors.New("set seconds to 5-3600 and provide at most 8 trackers")
	}
	return cfg, nil
}
