//go:build !demo

package app

import (
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

func delivery(db.Pools) mock.Delivery { return mock.Discard }
