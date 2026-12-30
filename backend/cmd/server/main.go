package main

import (
	"context"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pubobs/backend/internal/api"
	"github.com/pubobs/backend/internal/auth"
	"github.com/pubobs/backend/internal/config"
	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/db"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/jobs"
	"github.com/pubobs/backend/internal/storageresolver"
	"github.com/pubobs/backend/internal/store"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	if err := os.MkdirAll(cfg.RepoCacheDir, 0755); err != nil {
		log.Fatalf("create cache dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0755); err != nil {
		log.Fatalf("create db dir: %v", err)
	}

	database, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer database.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oidcClient, err := auth.NewOIDCClient(ctx, cfg.OIDCIssuer, cfg.OIDCClientID, cfg.OIDCClientSecret, cfg.BaseURL)
	if err != nil {
		log.Fatalf("init OIDC: %v", err)
	}
	providers := []*auth.NamedProvider{
		{ID: "oidc", Name: "Sign in with OIDC", Client: oidcClient},
	}
	if cfg.YandexClientID != "" && cfg.YandexClientSecret != "" {
		yandex := auth.NewYandexClient(cfg.YandexClientID, cfg.YandexClientSecret, cfg.BaseURL)
		providers = append(providers, &auth.NamedProvider{ID: "yandex", Name: "Sign in with Yandex", Client: yandex})
	}

	appStore := store.New(database)

	// Any repo left in "running" from a previous process is stale (a migration
	// goroutine cannot outlive its process) — reset it so it isn't wedged.
	if n, err := appStore.ResetRunningMigrations(ctx); err != nil {
		log.Fatalf("reset running migrations: %v", err)
	} else if n > 0 {
		log.Printf("reset %d stale 'running' migration(s) to 'failed' at boot", n)
	}
	if n, err := appStore.PruneEscapedGhostNotes(ctx); err != nil {
		log.Printf("prune percent-encoded note rows: %v", err)
	} else if n > 0 {
		log.Printf("removed %d note row(s) stored under a percent-encoded path", n)
	}
	// Temporary clones left by imports that died with the process hold
	// plaintext content and credentialed remote URLs.
	if n, err := api.SweepStaleImportTemps(os.TempDir(), time.Hour); err != nil {
		log.Printf("sweep stale import temp clones: %v (removed %d)", err, n)
	} else {
		log.Printf("removed %d stale import temp clone(s) at boot", n)
	}

	storageSettings, err := loadOrSeedStorageSettings(ctx, appStore, cfg)
	if err != nil {
		log.Fatalf("load storage settings: %v", err)
	}

	assetKeyBytes, err := hex.DecodeString(storageSettings.AssetEncryptionKey)
	if err != nil || len(assetKeyBytes) != 32 {
		log.Fatalf("invalid asset encryption key in storage_settings")
	}
	if err := convertLegacyStorageSettings(ctx, appStore, storageSettings); err != nil {
		log.Fatalf("convert legacy storage settings: %v", err)
	}
	resolver, err := storageresolver.New(appStore, cfg.RenderDir, cfg.AssetDir, cfg.ContentDir, assetKeyBytes)
	if err != nil {
		log.Fatalf("storage resolver: %v", err)
	}

	repoCache := gitcache.NewCache(cfg.RepoCacheDir)
	repoCache.SetGitTimeouts(cfg.GitCloneTimeout, cfg.GitFetchTimeout)
	repoCache.SetLocalOpTimeout(cfg.GitLocalOpTimeout)

	deps := &api.Deps{
		Store:         appStore,
		Cache:         repoCache,
		Auth:          auth.NewSessionStore(),
		OIDCProviders: providers,
		Config:        cfg,
		Resolver:      resolver,
		Content: func(ctx context.Context, repoID string) (*contentstore.Store, error) {
			blobs, err := resolver.ContentStoreFor(ctx, repoID)
			if err != nil {
				return nil, err
			}
			return contentstore.New(blobs, appStore), nil
		},
		Update: api.NewUpdateManager(cfg),
	}

	jobs.StartEvictionJob(ctx, deps.Store, deps.Cache, cfg)

	router := api.BuildRouter(deps)
	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      router,
		ReadTimeout:  300 * time.Second,
		WriteTimeout: 300 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("shutting down...")
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		srv.Shutdown(shutCtx)
		cancel()
	}()

	log.Printf("Pentaflake backend %s listening on :%s", api.Version, cfg.Port)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}
