package prreview

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeGatewayOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"bare hostname", "https://gateway.example.invalid", "https://gateway.example.invalid"},
		{"normalized hostname and default port", "HTTPS://Gateway.EXAMPLE.invalid:00443/", "https://gateway.example.invalid"},
		{"nondefault port", "https://gateway.example.invalid:8443/", "https://gateway.example.invalid:8443"},
		{"ipv4", "https://127.0.0.1:8443/", "https://127.0.0.1:8443"},
		{"ipv6", "https://[2001:db8::0001]:8443/", "https://[2001:db8::1]:8443"},
		{"empty", "", ""},
		{"oversized", "https://" + strings.Repeat("a", 513), ""},
		{"cleartext", "http://gateway.example.invalid", ""},
		{"relative", "//gateway.example.invalid", ""},
		{"opaque URL", "https:gateway.example.invalid", ""},
		{"userinfo", "https://user:fixture@gateway.example.invalid", ""},
		{"path", "https://gateway.example.invalid/agents", ""},
		{"encoded slash", "https://gateway.example.invalid/%2f", ""},
		{"empty query", "https://gateway.example.invalid?", ""},
		{"empty fragment", "https://gateway.example.invalid#", ""},
		{"empty host", "https://:8443", ""},
		{"invalid label", "https://gateway..example.invalid", ""},
		{"long label", "https://" + strings.Repeat("a", 64) + ".invalid", ""},
		{"long hostname", "https://" + strings.Repeat(strings.Repeat("a", 63)+".", 4) + "invalid", ""},
		{"trailing colon", "https://gateway.example.invalid:", ""},
		{"invalid port", "https://gateway.example.invalid:65536", ""},
		{"zero port", "https://gateway.example.invalid:0", ""},
		{"invalid IPv6", "https://[gateway.example.invalid]", ""},
		{"IPv6 with zone", "https://[fe80::1%25fixture]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizeGatewayOrigin(tc.raw)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
