package webhookaddr_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/usecase/webhookaddr"
)

func TestForbidden_RangesOfTheSpec(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.255.255.254", "10.0.0.5", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "169.254.0.1", "100.64.0.1", "0.0.0.0", "0.1.2.3", "224.0.0.1", "255.255.255.255",
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "240.0.0.1",
		"::1", "::", "fe80::1", "fc00::1", "fd12:3456::1", "ff02::1", "2001:db8::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.5", "::ffff:169.254.169.254", "64:ff9b::7f00:1",
	}
	for _, s := range blocked {
		require.Truef(t, webhookaddr.Forbidden(netip.MustParseAddr(s)), "%s must be forbidden", s)
	}
	require.True(t, webhookaddr.Forbidden(netip.Addr{}), "an invalid address is refused")
}

func TestForbidden_PublicAddressesPass(t *testing.T) {
	for _, s := range []string{"93.184.216.34", "8.8.8.8", "172.32.0.1", "100.63.255.255", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		require.Falsef(t, webhookaddr.Forbidden(netip.MustParseAddr(s)), "%s must be allowed", s)
	}
}
