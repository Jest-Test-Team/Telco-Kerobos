package adapter_test

import (
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adaptertest"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

// Every adapter of the registry runs the shared suite.
func TestSuite(t *testing.T) {
	for _, id := range []string{"mock-camara", "mock-sms", "mock-voice"} {
		t.Run(id, func(t *testing.T) {
			adaptertest.Run(t, adaptertest.Entry{ID: id, New: func(t *testing.T, _ adaptertest.Dialer) (adapter.Backend,
				wire.Descriptor, adaptertest.Provider) {
				b, d, err := adapter.Mock(id, mock.Discard, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				wrapped, stub := adaptertest.Wrap(b)
				return wrapped, d, stub
			}})
		})
	}
	if _, _, err := adapter.Mock("live-sms", mock.Discard, time.Now); err == nil {
		t.Error("an unknown adapter was built")
	}
}
