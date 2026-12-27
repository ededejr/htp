package probe

import (
	"errors"
	"net/netip"
)

const (
	// ResultPort is the worker's private HTTP port.
	ResultPort = 8080
	// MaxResultBytes bounds one region's encoded JSON Lines batch.
	MaxResultBytes = 2 << 20
)

// ErrResultsTooLarge indicates that the entire batch must be discarded.
var ErrResultsTooLarge = errors.New("probe results exceed 2 MiB")

// PrivateIP accepts only an unscoped Fly 6PN address. Neither end should
// ever fall back to a wildcard listener, public address or DNS name.
func PrivateIP(raw string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(raw)
	if err != nil || ip.Zone() != "" || !netip.MustParsePrefix("fdaa::/16").Contains(ip) {
		return netip.Addr{}, errors.New("expected a private Fly 6PN address")
	}
	return ip, nil
}
