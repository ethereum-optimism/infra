package provider

import (
	"testing"

	"github.com/ethereum-optimism/optimism/op-ufm/pkg/config"
)

func TestSignerTLSConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.SignerServiceConfig
		enabled bool
	}{
		{
			name: "all files set",
			cfg: config.SignerServiceConfig{
				TLSCaCert: "/certs/ca.crt",
				TLSCert:   "/certs/tls.crt",
				TLSKey:    "/certs/tls.key",
			},
			enabled: true,
		},
		{
			name:    "no files set",
			cfg:     config.SignerServiceConfig{},
			enabled: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := signerTLSConfig(&tt.cfg)
			if got.Enabled != tt.enabled {
				t.Fatalf("Enabled = %v, want %v", got.Enabled, tt.enabled)
			}
			if got.TLSCaCert != tt.cfg.TLSCaCert || got.TLSCert != tt.cfg.TLSCert || got.TLSKey != tt.cfg.TLSKey {
				t.Fatalf("file paths not propagated: %+v", got)
			}
		})
	}
}
