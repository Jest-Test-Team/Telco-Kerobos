//go:build demo

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
)

const demoBuild = true

const keysFile = ".local/demo-keys.json"

func demoSeed(ctx context.Context, cfg *config.Config, admin *pgxpool.Config) error {
	ring, err := keys.LoadOrCreate(cfg.KeysDir)
	if err != nil {
		return err
	}
	tenants, err := seed.Run(ctx, admin, ring, "demo-a", "demo-b")
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(seed.File{Version: 1, BaseURL: "http://" + cfg.Listen, Tenants: tenants}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keysFile), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(keysFile), "demo-keys-*") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), keysFile); err != nil {
		return err
	}
	fmt.Println("wrote", keysFile)
	return nil
}
