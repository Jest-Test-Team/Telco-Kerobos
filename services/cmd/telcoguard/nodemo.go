//go:build !demo

package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
)

const demoBuild = false

func testIDP(context.Context, *config.Config) error {
	return errors.New("test-idp exists only in builds with -tags demo")
}

func demoSeed(context.Context, *config.Config, *pgxpool.Config) error {
	return errors.New("demo-seed exists only in builds with -tags demo")
}
