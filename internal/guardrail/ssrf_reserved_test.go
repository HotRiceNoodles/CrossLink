package guardrail

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit #23: the policy knew the private and link-local ranges only. The
// other special-use blocks passed as ordinary public addresses, and so did
// the NAT64, 6to4 and IPv4-compatible spellings of addresses that are denied
// outright in IPv4. Not parallel, like the rest of the allowlist tests: the
// allowlist is package state.

// strictPolicy starts a test under the default policy (no allowlist).
func strictPolicy(t *testing.T) {
	t.Helper()
	require.NoError(t, SetInternalAllowlist(nil))
	restoreStrict(t)
}

func TestClassifyIP_SpecialUseAndV4Carrying(t *testing.T) {
	strictPolicy(t)
	for _, tt := range []struct {
		ip   string
		want ipClass
	}{
		// Carrier-grade NAT is soft-restricted; its metadata address is denied.
		{"100.64.0.1", ipRestricted},
		{"100.127.255.254", ipRestricted},
		{"100.100.100.200", ipDenied},
		{"100.63.255.255", ipPublic},
		{"100.128.0.1", ipPublic},
		// The other special-use blocks.
		{"192.0.0.1", ipRestricted},
		{"192.0.2.1", ipRestricted},
		{"198.18.0.1", ipRestricted},
		{"198.19.255.254", ipRestricted},
		{"198.51.100.1", ipRestricted},
		{"203.0.113.1", ipRestricted},
		{"240.0.0.1", ipRestricted},
		{"255.255.255.254", ipRestricted},
		// "This network" is a red line.
		{"0.0.0.0", ipDenied},
		{"0.1.2.3", ipDenied},
		// Spellings of red-line hosts.
		{"64:ff9b::a9fe:a9fe", ipDenied},     // NAT64: 169.254.169.254
		{"64:ff9b::6464:64c8", ipDenied},     // NAT64: 100.100.100.200
		{"64:ff9b:1::a9fe:a9fe", ipDenied},   // local-use NAT64 prefix
		{"2002:a9fe:a9fe::", ipDenied},       // 6to4: 169.254.169.254
		{"::a9fe:a9fe", ipDenied},            // IPv4-compatible: 169.254.169.254
		{"::ffff:169.254.169.254", ipDenied}, // IPv4-mapped
		{"::", ipDenied},                     // IPv4-compatible: the unspecified address
		{"::1", ipDenied},                    // loopback, whatever its tail says
		// Spellings of restricted hosts.
		{"64:ff9b::a00:1", ipRestricted},     // NAT64: 10.0.0.1
		{"64:ff9b::6464:64c9", ipRestricted}, // NAT64: 100.100.100.201
		{"2002:c0a8:0101::", ipRestricted},   // 6to4: 192.168.1.1
		{"64:ff9b:1::808:808", ipRestricted}, // local-use NAT64 stays internal
		{"::808:808", ipRestricted},          // the deprecated form has no valid target
		// Spellings of public hosts in the routable transition blocks.
		{"64:ff9b::808:808", ipPublic}, // NAT64: 8.8.8.8
		{"2002:0808:0808::", ipPublic}, // 6to4: 8.8.8.8
		// Ordinary addresses are unaffected.
		{"8.8.8.8", ipPublic},
		{"2606:4700::1111", ipPublic},
		{"10.0.0.1", ipRestricted},
		{"fe80::1", ipDenied},
	} {
		ip := net.ParseIP(tt.ip)
		require.NotNil(t, ip, tt.ip)
		assert.Equal(t, tt.want, classifyIP(ip), "classifyIP(%s)", tt.ip)
		assert.Equal(t, tt.want == ipDenied, isHardDeniedIP(ip), "isHardDeniedIP(%s)", tt.ip)
		assert.Equal(t, tt.want != ipPublic, isRestrictedIP(ip), "isRestrictedIP(%s)", tt.ip)
		assert.Equal(t, tt.want != ipPublic, blockedIP(ip), "blockedIP(%s) with no allowlist", tt.ip)
	}
}

func TestValidateInternalAllowlist_SpecialUseRanges(t *testing.T) {
	strictPolicy(t)
	for _, cidr := range []string{
		"100.64.0.0/11", // the half of carrier-grade NAT without the metadata address
		"192.0.2.0/24", "198.18.0.0/15", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "2002::/16",
	} {
		_, err := ValidateInternalAllowlist([]string{cidr})
		assert.NoError(t, err, "%s", cidr)
	}
	for _, cidr := range []string{
		"100.64.0.0/10", // contains the Alibaba metadata address
		"100.96.0.0/11", // and so does this half
		"0.0.0.0/8",     // "this network" is a red line
		"::/96",         // the deprecated IPv4-compatible form has no valid target
		"8.8.8.0/24",    // public space
	} {
		_, err := ValidateInternalAllowlist([]string{cidr})
		assert.Error(t, err, "%s", cidr)
	}
	_, err := ValidateInternalAllowlist([]string{"100.96.0.0/11"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlaps cloud-metadata block")
}

func TestBlockedIP_SpecialUseRangesThroughAllowlist(t *testing.T) {
	strictPolicy(t)
	ApplyInternalAllowlist(mustPrefixes(t, "100.64.0.0/11", "64:ff9b::/96"))
	assert.False(t, blockedIP(mustIP(t, "100.64.0.1")))
	assert.True(t, blockedIP(mustIP(t, "100.100.100.200")), "the metadata address stays denied")
	// The NAT64 spelling of a private host is admitted by the NAT64 prefix,
	// not by an entry for the IPv4 range.
	assert.False(t, blockedIP(mustIP(t, "64:ff9b::a00:1")))
	assert.True(t, blockedIP(mustIP(t, "64:ff9b::a9fe:a9fe")), "a red-line host stays denied in every spelling")
}

func TestSSRFReservedTargetsRefusedAtAdmissionAndDial(t *testing.T) {
	strictPolicy(t)
	dial := NewSSRFSafeDialer(time.Second)
	for _, target := range []string{
		"100.64.0.1", "198.18.0.1", "0.1.2.3", "::808:808",
		"64:ff9b::a00:1", "64:ff9b::a9fe:a9fe", "2002:a9fe:a9fe::", "::a9fe:a9fe",
	} {
		_, err := resolveAndCheck(context.Background(), target)
		require.Error(t, err, "resolveAndCheck(%s)", target)
		kind, _, _ := OutboundErrorInfo(err)
		assert.Equal(t, "restricted", kind, "resolveAndCheck(%s)", target)

		if _, err := dial(context.Background(), "tcp", net.JoinHostPort(target, "80")); err == nil || !strings.Contains(err.Error(), "restricted") {
			t.Errorf("dial(%s) = %v, want a restricted-address refusal", target, err)
		}
	}

	// The admin-facing admission for provider and MCP server URLs.
	_, err := ValidateURLSafetyDetail("http://198.18.0.1/v1")
	kind, _, _ := OutboundErrorInfo(err)
	assert.Equal(t, "restricted", kind)
}
