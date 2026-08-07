package pgbouncer

import (
	"net"
	"net/netip"
	"sort"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// localInterfaceAddresses returns the canonical unicast addresses currently
// assigned to this server. PgBouncer can bind only local addresses; exposing
// this list also lets the panel distinguish a server bind address from an app
// client's source address.
func localInterfaceAddresses() ([]string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, raw := range addrs {
		prefix, err := netip.ParsePrefix(raw.String())
		if err != nil {
			continue
		}
		addr := prefix.Addr().Unmap()
		if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() {
			continue
		}
		canonical := addr.String()
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	sort.Strings(out)
	return out, nil
}

// AvailableListenAddresses reports the server addresses an operator can safely
// choose as exact PgBouncer bind targets. Failure is non-fatal for status views,
// but a requested non-loopback bind is still rejected if it cannot be verified.
func (m *Manager) AvailableListenAddresses() ([]string, error) {
	if m == nil || m.hostAddrs == nil {
		return nil, core.InternalError("pgbouncer: no host address resolver configured")
	}
	return m.hostAddrs()
}

// validateListenAddressesOnHost prevents a common but disruptive mistake:
// entering the app server's IP as listen_addr. listen_addr is a local bind
// target, not a source allowlist, so every explicit non-loopback address must be
// assigned to this database server before any config file or service is touched.
func (m *Manager) validateListenAddressesOnHost(raw string) error {
	normalized, err := normalizeListenAddr(raw)
	if err != nil || normalized == "*" {
		return err
	}
	requested := strings.Split(normalized, ",")
	needsLookup := false
	for _, value := range requested {
		addr, _ := netip.ParseAddr(value)
		if !addr.IsLoopback() {
			needsLookup = true
			break
		}
	}
	if !needsLookup {
		return nil
	}
	available, err := m.AvailableListenAddresses()
	if err != nil {
		return core.InternalError("pgbouncer: inspect this server's network addresses before changing the listener").Wrap(err)
	}
	local := make(map[string]bool, len(available))
	for _, value := range available {
		addr, err := netip.ParseAddr(value)
		if err == nil {
			local[addr.Unmap().String()] = true
		}
	}
	for _, value := range requested {
		addr, _ := netip.ParseAddr(value)
		if addr.IsLoopback() || local[addr.Unmap().String()] {
			continue
		}
		hint := "choose an IP currently assigned to this database server; listen_addr is a bind target, not an app-client allowlist"
		if len(available) > 0 {
			hint += " (detected: " + strings.Join(available, ", ") + ")"
		}
		return core.ValidationError("PgBouncer cannot listen on %s because that address is not assigned to this server", value).WithHint(hint)
	}
	return nil
}
