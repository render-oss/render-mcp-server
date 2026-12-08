package postgres

import (
	"net/netip"
	"testing"

	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	unknownEgressAdvice = "To query it, add the IP address this MCP server connects from to the allowlist " +
		"in the Networking section of the database's page in the Render Dashboard. " +
		"If the MCP server runs on your own machine, that is your public IP address."
	fixedEgressAdvicePrefix = "To query it, add the following to the allowlist " +
		"in the Networking section of the database's page in the Render Dashboard: "
	fixedEgressAdviceSuffix = ". The MCP server can connect from any address listed, so add all of them."
)

// egressFrom returns the egress of a server that connects from the given IP addresses.
func egressFrom(t *testing.T, ips ...string) fixedEgress {
	t.Helper()
	egress := fixedEgress{}
	for _, ip := range ips {
		addr, err := netip.ParseAddr(ip)
		require.NoError(t, err)
		egress.ips = append(egress.ips, addr)
	}
	return egress
}

// allowList returns an IP allowlist with one entry per CIDR block.
func allowList(cidrBlocks ...string) []client.CidrBlockAndDescription {
	var entries []client.CidrBlockAndDescription
	for _, cidrBlock := range cidrBlocks {
		entries = append(entries, client.CidrBlockAndDescription{CidrBlock: cidrBlock})
	}
	return entries
}

func TestEgressFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    Egress
		wantErr string
	}{
		{name: "empty value is unknown", value: "", want: unknownEgress{}},
		{name: "blank value is unknown", value: "  ", want: unknownEgress{}},
		{name: "one address", value: "192.0.2.1", want: egressFrom(t, "192.0.2.1")},
		{
			name:  "list keeps its order and drops spaces",
			value: " 192.0.2.2 , 192.0.2.1,2001:db8::1 ",
			want:  egressFrom(t, "192.0.2.2", "192.0.2.1", "2001:db8::1"),
		},
		{
			name:    "hostname is not an address",
			value:   "192.0.2.1,db.example.com",
			wantErr: `MCP_EGRESS_IPS: "db.example.com" is not an IP address`,
		},
		{
			name:    "CIDR block is not an address",
			value:   "192.0.2.0/24",
			wantErr: `MCP_EGRESS_IPS: "192.0.2.0/24" is not an IP address`,
		},
		{
			name:    "trailing comma leaves an empty entry",
			value:   "192.0.2.1,",
			wantErr: `MCP_EGRESS_IPS: "" is not an IP address`,
		},
		{
			name:    "IPv4-mapped IPv6 address",
			value:   "::ffff:192.0.2.1",
			wantErr: "MCP_EGRESS_IPS: ::ffff:192.0.2.1 must be a plain IPv4 or IPv6 address",
		},
		{
			name:    "address with a zone",
			value:   "fe80::1%eth0",
			wantErr: "MCP_EGRESS_IPS: fe80::1%eth0 must be a plain IPv4 or IPv6 address",
		},
		{
			name:    "address listed twice",
			value:   "192.0.2.1,192.0.2.2, 192.0.2.1",
			wantErr: "MCP_EGRESS_IPS: 192.0.2.1 is listed twice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EgressIPsEnv, tt.value)

			egress, err := EgressFromEnv()

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, egress)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, egress)
		})
	}
}

func TestEgressAllowlistAdvice(t *testing.T) {
	three := []string{"192.0.2.1", "192.0.2.2", "198.51.100.7"}

	tests := []struct {
		name      string
		egress    Egress
		allowList []client.CidrBlockAndDescription
		want      string
	}{
		{
			name:      "unknown egress and a restricted allowlist",
			egress:    unknownEgress{},
			allowList: allowList("203.0.113.0/24"),
			want:      unknownEgressAdvice,
		},
		{
			name:      "unknown egress and an empty allowlist",
			egress:    unknownEgress{},
			allowList: nil,
			want:      unknownEgressAdvice,
		},
		{
			name:      "unknown egress and an open allowlist",
			egress:    unknownEgress{},
			allowList: allowList("0.0.0.0/0"),
			want:      "",
		},
		{
			name:      "unknown egress and an open entry after others",
			egress:    unknownEgress{},
			allowList: allowList("203.0.113.0/24", "0.0.0.0/0"),
			want:      "",
		},
		{
			name:      "no address covered",
			egress:    egressFrom(t, three...),
			allowList: allowList("203.0.113.0/24"),
			want:      fixedEgressAdvicePrefix + "192.0.2.1/32, 192.0.2.2/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:      "empty allowlist covers nothing",
			egress:    egressFrom(t, three...),
			allowList: nil,
			want:      fixedEgressAdvicePrefix + "192.0.2.1/32, 192.0.2.2/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:      "one of three covered by its own entry",
			egress:    egressFrom(t, three...),
			allowList: allowList("203.0.113.0/24", "192.0.2.2/32"),
			want:      fixedEgressAdvicePrefix + "192.0.2.1/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:      "two of three covered by a wider entry",
			egress:    egressFrom(t, three...),
			allowList: allowList("192.0.2.0/24"),
			want:      fixedEgressAdvicePrefix + "198.51.100.7/32.",
		},
		{
			name:      "address just outside an entry is not covered",
			egress:    egressFrom(t, "192.0.2.127", "192.0.2.128"),
			allowList: allowList("192.0.2.0/25"),
			want:      fixedEgressAdvicePrefix + "192.0.2.128/32.",
		},
		{
			name:      "all covered across entries",
			egress:    egressFrom(t, three...),
			allowList: allowList("192.0.2.0/24", "198.51.100.7/32"),
			want:      "",
		},
		{
			name:      "all covered by an open allowlist",
			egress:    egressFrom(t, three...),
			allowList: allowList("0.0.0.0/0"),
			want:      "",
		},
		{
			name:      "entry that is not a CIDR block covers nothing",
			egress:    egressFrom(t, "192.0.2.1"),
			allowList: allowList("192.0.2.1", "office"),
			want:      fixedEgressAdvicePrefix + "192.0.2.1/32.",
		},
		{
			name:      "IPv6 address is not covered by an open IPv4 entry",
			egress:    egressFrom(t, "192.0.2.1", "2001:db8::1"),
			allowList: allowList("0.0.0.0/0"),
			want:      fixedEgressAdvicePrefix + "2001:db8::1/128.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.egress.allowlistAdvice(tt.allowList))
		})
	}
}

func TestEgressString(t *testing.T) {
	assert.Equal(t, "unknown", unknownEgress{}.String())
	assert.Equal(t, "192.0.2.1, 2001:db8::1", egressFrom(t, "192.0.2.1", "2001:db8::1").String())
}
