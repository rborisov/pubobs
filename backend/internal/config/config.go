package config

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultUpdateRepoURL = "https://github.com/rborisov/pubobs.git"
	DefaultUpdateBranch  = "main"
)

type Config struct {
	Port               string
	BaseURL            string
	OIDCIssuer         string
	OIDCClientID       string
	OIDCClientSecret   string
	YandexClientID     string
	YandexClientSecret string
	AdminEmail         string
	SecretKey          []byte
	RepoCacheDir       string
	RepoCacheTTL       time.Duration
	CacheCheckInterval time.Duration
	GitCloneTimeout    time.Duration // full/initial git clone before it's killed as failed (can legitimately be slow for large repos)
	GitFetchTimeout    time.Duration // incremental git fetch/push (FetchReset, InitializeIfEmpty, AddCommitPush) before it's killed as failed (expected to always be fast)
	GitLocalOpTimeout  time.Duration // local-only git ops (add/commit/rev-parse/ls-files/show/...) before killed as failed (safety net; expected to always be near-instant)
	DiskWarnPct        float64
	DiskCritPct        float64
	DBPath             string
	RenderStoreType    string // "local" (default) or "s3" — bootstrap default only, see storage_settings table
	RenderDir          string // base dir for local render-blob store
	AssetDir           string // base dir for local asset store
	ContentDir         string // base dir for local snapshot content store
	S3Endpoint         string
	S3Bucket           string
	S3AccessKey        string
	S3SecretKey        string
	S3Region           string
	S3UseSSL           bool
	UpdateRepoURL      string // git remote the in-app self-updater fetches from
	UpdateBranch       string // branch the in-app self-updater tracks
	UpdateInstallDir   string // live install dir the self-updater applies files into (matches install.sh's INSTALL_DIR)
}

func Load() (*Config, error) {
	home, _ := os.UserHomeDir()
	defaultCacheDir := filepath.Join(home, ".pubobs", "repos")
	defaultDBPath := filepath.Join(home, ".pubobs", "pubobs.db")
	if _, err := os.Stat("/data"); err == nil {
		defaultCacheDir = "/data/repos"
		defaultDBPath = "/data/db/pubobs.db"
	}

	cfg := &Config{
		Port:               getEnv("PUBOBS_PORT", "8080"),
		BaseURL:            getEnv("PUBOBS_BASE_URL", ""),
		OIDCIssuer:         getEnv("PUBOBS_OIDC_ISSUER", ""),
		OIDCClientID:       getEnv("PUBOBS_OIDC_CLIENT_ID", ""),
		OIDCClientSecret:   getEnv("PUBOBS_OIDC_CLIENT_SECRET", ""),
		YandexClientID:     getEnv("PUBOBS_YANDEX_CLIENT_ID", ""),
		YandexClientSecret: getEnv("PUBOBS_YANDEX_CLIENT_SECRET", ""),
		AdminEmail:         getEnv("PUBOBS_ADMIN_EMAIL", ""),
		RepoCacheDir:       getEnv("PUBOBS_REPO_CACHE_DIR", defaultCacheDir),
		DBPath:             getEnv("PUBOBS_DB_PATH", defaultDBPath),
	}

	defaultRenderDir := filepath.Join(home, ".pubobs", "renders")
	defaultAssetDir := filepath.Join(home, ".pubobs", "assets")
	defaultContentDir := filepath.Join(home, ".pubobs", "content")
	if _, err := os.Stat("/data"); err == nil {
		defaultRenderDir = "/data/renders"
		defaultAssetDir = "/data/assets"
		defaultContentDir = "/data/content"
	}
	cfg.RenderStoreType = getEnv("PUBOBS_RENDER_STORE", "local")
	cfg.RenderDir = getEnv("PUBOBS_RENDER_DIR", defaultRenderDir)
	cfg.AssetDir = getEnv("PUBOBS_ASSET_DIR", defaultAssetDir)
	cfg.ContentDir = getEnv("PUBOBS_CONTENT_DIR", defaultContentDir)
	cfg.S3Endpoint = getEnv("PUBOBS_S3_ENDPOINT", "")
	cfg.S3Bucket = getEnv("PUBOBS_S3_BUCKET", "")
	cfg.S3AccessKey = getEnv("PUBOBS_S3_ACCESS_KEY", "")
	cfg.S3SecretKey = getEnv("PUBOBS_S3_SECRET_KEY", "")
	cfg.S3Region = getEnv("PUBOBS_S3_REGION", "")
	cfg.S3UseSSL = getEnv("PUBOBS_S3_USE_SSL", "true") != "false"
	cfg.UpdateRepoURL = getEnv("PUBOBS_UPDATE_REPO_URL", DefaultUpdateRepoURL)
	cfg.UpdateBranch = getEnv("PUBOBS_UPDATE_BRANCH", DefaultUpdateBranch)
	cfg.UpdateInstallDir = getEnv("PUBOBS_UPDATE_INSTALL_DIR", "/opt/pubobs")
	cfg.UpdateRepoURL, cfg.UpdateBranch = NormalizeUpdateSettings(cfg.UpdateRepoURL, cfg.UpdateBranch)

	if raw := os.Getenv("PUBOBS_SECRET_KEY"); raw != "" {
		key, err := hex.DecodeString(raw)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("PUBOBS_SECRET_KEY must be 64 hex chars (32 bytes)")
		}
		cfg.SecretKey = key
	} else {
		return nil, fmt.Errorf("PUBOBS_SECRET_KEY is required")
	}

	var err error
	if cfg.RepoCacheTTL, err = parseDuration("PUBOBS_REPO_CACHE_TTL", "24h"); err != nil {
		return nil, err
	}
	if cfg.CacheCheckInterval, err = parseDuration("PUBOBS_CACHE_CHECK_INTERVAL", "1h"); err != nil {
		return nil, err
	}
	if cfg.GitCloneTimeout, err = parseDuration("PUBOBS_GIT_CLONE_TIMEOUT", "3m"); err != nil {
		return nil, err
	}
	if cfg.GitFetchTimeout, err = parseDuration("PUBOBS_GIT_FETCH_TIMEOUT", "25s"); err != nil {
		return nil, err
	}
	if cfg.GitLocalOpTimeout, err = parseDuration("PUBOBS_GIT_LOCAL_OP_TIMEOUT", "2m"); err != nil {
		return nil, err
	}
	if cfg.DiskWarnPct, err = parseFloat("PUBOBS_DISK_WARN_PCT", 20); err != nil {
		return nil, err
	}
	if cfg.DiskCritPct, err = parseFloat("PUBOBS_DISK_CRIT_PCT", 5); err != nil {
		return nil, err
	}

	for _, check := range []struct{ name, val string }{
		{"PUBOBS_BASE_URL", cfg.BaseURL},
		{"PUBOBS_OIDC_ISSUER", cfg.OIDCIssuer},
		{"PUBOBS_OIDC_CLIENT_ID", cfg.OIDCClientID},
		{"PUBOBS_OIDC_CLIENT_SECRET", cfg.OIDCClientSecret},
	} {
		if check.val == "" {
			return nil, fmt.Errorf("%s is required", check.name)
		}
	}

	return cfg, nil
}

// NormalizeUpdateSettings rewrites Gogs-era update settings that still point
// at a self-hosted develop branch. install.sh and the in-app updater both
// track GitHub main; leaving develop configured makes Check() report an
// ancient SHA as "available".
func NormalizeUpdateSettings(repoURL, branch string) (string, string) {
	repo := strings.TrimSpace(repoURL)
	br := strings.TrimSpace(branch)
	if br == "develop" || strings.Contains(strings.ToLower(repo), "gogs") {
		return DefaultUpdateRepoURL, DefaultUpdateBranch
	}
	return repo, br
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseDuration(key, def string) (time.Duration, error) {
	raw := getEnv(key, def)
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q: %w", key, raw, err)
	}
	return d, nil
}

func parseFloat(key string, def float64) (float64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid number %q: %w", key, raw, err)
	}
	return f, nil
}
