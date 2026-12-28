//go:build !demo

package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

const demoBuild = false

func testIDP(context.Context, *config.Config) error {
	return errors.New("test-idp exists only in builds with -tags demo")
}

// controlled: builds without the demo tag cannot be told to fail.
func controlled(string, adapter.Backend, *slog.Logger) (adapter.Backend, func(), error) {
	return adapter.Backend{}, nil, errors.New("--control exists only in builds with -tags demo")
}

// inbox: builds without the demo tag have none.
func inbox(context.Context, string) (mock.Delivery, func(), error) {
	return mock.Discard, func() {}, nil
}

func demoSeed(context.Context, *config.Config, *pgxpool.Config) error {
	return errors.New("demo-seed exists only in builds with -tags demo")
}
