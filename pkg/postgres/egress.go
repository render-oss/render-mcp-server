package postgres

import (
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/render-oss/render-mcp-server/pkg/client"
)

// EgressIPsEnv is the env var that lists the IP addresses this server connects to databases from, comma-separated.
const EgressIPsEnv = "MCP_EGRESS_IPS"

const allowlistLocation = "in the Networking section of the database's page in the Render Dashboard"

// Egress writes the advice query_render_postgres gives when a database's IP allowlist may exclude this server.
type Egress interface {
	fmt.Stringer
	// allowlistAdvice returns what to add to allowList so this server can connect, or "" when it has nothing to add.
	allowlistAdvice(allowList []client.CidrBlockAndDescription) string
}

// EgressFromEnv reads MCP_EGRESS_IPS. Empty means the addresses are unknown.
// A value that isn't a list of distinct IPv4 or IPv6 addresses is an error.
func EgressFromEnv() (Egress, error) {
	value := strings.TrimSpace(os.Getenv(EgressIPsEnv))
	if value == "" {
		return unknownEgress{}, nil
	}

	var ips []netip.Addr
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		ip, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not an IP address: %w", EgressIPsEnv, entry, err)
		}
		if ip.Is4In6() || ip.Zone() != "" {
			return nil, fmt.Errorf("%s: %s must be a plain IPv4 or IPv6 address", EgressIPsEnv, ip)
		}
		if slices.Contains(ips, ip) {
			return nil, fmt.Errorf("%s: %s is listed twice", EgressIPsEnv, ip)
		}
		ips = append(ips, ip)
	}
	return fixedEgress{ips: ips}, nil
}

// unknownEgress is a server whose outbound IP addresses aren't configured, such as one on a laptop.
type unknownEgress struct{}

func (unknownEgress) String() string { return "unknown" }

func (unknownEgress) allowlistAdvice(allowList []client.CidrBlockAndDescription) string {
	for _, entry := range allowList {
		if entry.CidrBlock == "0.0.0.0/0" {
			return ""
		}
	}
	return "To query it, add the IP address this MCP server connects from to the allowlist " + allowlistLocation + ". " +
		"If the MCP server runs on your own machine, that is your public IP address."
}

// fixedEgress is a server that connects from a known set of IP addresses.
type fixedEgress struct {
	ips []netip.Addr
}

func (e fixedEgress) String() string {
	ips := make([]string, len(e.ips))
	for i, ip := range e.ips {
		ips[i] = ip.String()
	}
	return strings.Join(ips, ", ")
}

func (e fixedEgress) allowlistAdvice(allowList []client.CidrBlockAndDescription) string {
	var allowed []netip.Prefix
	for _, entry := range allowList {
		// An entry that isn't a CIDR block covers no address.
		if prefix, err := netip.ParsePrefix(entry.CidrBlock); err == nil {
			allowed = append(allowed, prefix)
		}
	}

	var missing []string
	for _, ip := range e.ips {
		if !slices.ContainsFunc(allowed, func(prefix netip.Prefix) bool { return prefix.Contains(ip) }) {
			missing = append(missing, netip.PrefixFrom(ip, ip.BitLen()).String())
		}
	}
	if len(missing) == 0 {
		return ""
	}
	advice := "To query it, add the following to the allowlist " + allowlistLocation + ": " +
		strings.Join(missing, ", ") + "."
	if len(missing) > 1 {
		advice += " The MCP server can connect from any address listed, so add all of them."
	}
	return advice
}
