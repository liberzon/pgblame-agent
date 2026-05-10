package config

import (
	"errors"
	"os"
	"strconv"
	"time"
)

type Config struct {
	DatabaseURL    string
	Token          string
	DashboardURL   string
	DataDir        string
	SampleInterval time.Duration
}

func FromEnv() (*Config, error) {
	c := &Config{
		DatabaseURL:    os.Getenv("PGBLAME_DATABASE_URL"),
		Token:          os.Getenv("PGBLAME_TOKEN"),
		DashboardURL:   getenvDefault("PGBLAME_DASHBOARD_URL", "https://pgblame.com"),
		DataDir:        getenvDefault("PGBLAME_DATA_DIR", defaultDataDir()),
		SampleInterval: 60 * time.Second,
	}

	if v := os.Getenv("PGBLAME_SAMPLE_INTERVAL_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, errors.New("PGBLAME_SAMPLE_INTERVAL_SECONDS must be an integer")
		}
		if n < 30 || n > 600 {
			return nil, errors.New("PGBLAME_SAMPLE_INTERVAL_SECONDS must be between 30 and 600")
		}
		c.SampleInterval = time.Duration(n) * time.Second
	}

	return c, nil
}

func (c *Config) RequireDatabaseURL() error {
	if c.DatabaseURL == "" {
		return errors.New("PGBLAME_DATABASE_URL is required")
	}
	return nil
}

func (c *Config) RequireToken() error {
	if c.Token == "" {
		return errors.New("PGBLAME_TOKEN is required")
	}
	return nil
}

func getenvDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func defaultDataDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home + "/.pgblame"
	}
	return "/var/lib/pgblame"
}
