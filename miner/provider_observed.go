package miner

import (
	"net/netip"
	"os"
	"strings"

	"github.com/urnetwork/connect"
)

// publishObservedPublicIP tells the provider-local guard which public address
// this host is reachable from, so a client-named destination that resolves to
// it or to a NAT gateway's address is refused at dial. A gateway address never
// appears on an interface, so this is how the guard learns it when the operator
// or container startup sets URNETWORK_PUBLIC_IP.
func publishObservedPublicIP(value string) bool {
	return publishObservedPublicIPWith(value, connect.SetProviderObservedAddresses)
}

func publishObservedPublicIPWith(value string, set func([]netip.Addr)) bool {
	if set == nil {
		return false
	}
	var addrs []netip.Addr
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			continue
		}
		addrs = append(addrs, addr.Unmap())
	}
	if len(addrs) == 0 {
		return false
	}
	set(addrs)
	return true
}

func publishObservedPublicIPFromEnv() bool {
	return publishObservedPublicIP(os.Getenv("URNETWORK_PUBLIC_IP"))
}
