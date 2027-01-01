package adapter

import (
	"fmt"
	"strings"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
)

// Mock is the registry of simulated adapters: the kind is the start of the id, so there can be a second of each.
// operatorNow is the fake operator's own clock.
func Mock(id string, delivery mock.Delivery, operatorNow func() time.Time) (Backend, wire.Descriptor, error) {
	d := wire.Descriptor{Protocol: wire.Protocol, ID: id, Environment: "mock", Countries: []string{"*"},
		MaxDeadlineMS: 5000}
	var b Backend
	messenger := &mock.Messenger{Name: id, Deliver: delivery}
	switch {
	case strings.HasPrefix(id, "mock-camara"):
		camara := &mock.Camara{Name: id, Operator: &mock.Operator{Now: operatorNow}}
		b.Network, b.SimSwap = camara, camara
		d.Capabilities = []string{wire.CapNetwork, wire.CapSimSwap}
	case strings.HasPrefix(id, "mock-sms"):
		b.SMS, d.Capabilities = messenger, []string{wire.CapSMS}
	case strings.HasPrefix(id, "mock-voice"):
		b.Voice, d.Capabilities = messenger, []string{wire.CapVoice}
	default:
		return b, d, fmt.Errorf("there is no simulated adapter %q", id)
	}
	if b.SMS != nil || b.Voice != nil {
		// without its secret, which the process reads from its certificate directory, every callback is refused
		b.Reports = &mock.Reports{}
		d.Capabilities = append(d.Capabilities, wire.CapReports)
	}
	return b, d, nil
}
