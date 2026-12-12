package config

import (
	"fmt"
	"net/netip"
	"slices"
)

// Both kernel mergers protect the generated primary inbound.
func validateStandaloneListeners(instances []*Config) error {
	type listener struct {
		address netip.Addr
		owner   string
	}
	type socket struct {
		port    int
		network string
	}
	bound := make(map[socket][]listener)
	for _, inst := range instances {
		if inst == nil || !inst.IsStandalone() {
			continue
		}
		node := inst.Standalone.Node
		host := node.ListenIP
		if host == "" {
			host = "::"
		}
		address, err := netip.ParseAddr(host)
		if err != nil {
			continue
		}
		address = address.Unmap()
		for _, network := range standaloneTransports(node) {
			key := socket{node.ServerPort, network}
			for _, other := range bound[key] {
				if address == other.address || wildcardCovers(address, other.address) || wildcardCovers(other.address, address) {
					return fmt.Errorf("standalone listeners %s and %s conflict on %s port %d (%s and %s)", other.owner, inst.InstanceID, network, key.port, other.address, address)
				}
			}
			bound[key] = append(bound[key], listener{address, inst.InstanceID})
		}
	}
	return nil
}

func checkHealthListener(port int, inst *Config) error {
	if port > 0 && inst.IsStandalone() {
		node := inst.Standalone.Node
		if node.ServerPort == port && slices.Contains(standaloneTransports(node), "tcp") {
			id, err := inst.EffectiveInstanceID()
			if err != nil {
				return err
			}
			return fmt.Errorf("health_port %d conflicts with standalone instance %s on tcp", port, id)
		}
	}
	return nil
}

func wildcardCovers(wild, addr netip.Addr) bool {
	return wild.IsUnspecified() && (wild.Is6() || addr.Is4())
}

func standaloneTransports(n StandaloneNodeConfig) []string {
	switch n.Protocol {
	case "shadowsocks", "naive":
		return []string{"tcp", "udp"}
	case "hysteria", "hysteria2", "tuic":
		return []string{"udp"}
	case "anytls", "http", "socks":
		return []string{"tcp"}
	case "vmess", "vless", "trojan":
		switch n.Network {
		case "quic", "kcp", "mkcp":
			return []string{"udp"}
		case "", "tcp", "raw", "ws", "websocket", "grpc", "http", "h2", "httpupgrade", "xhttp", "splithttp":
			return []string{"tcp"}
		}
	case "mieru":
		switch n.Transport {
		case "UDP", "udp":
			return []string{"udp"}
		case "", "TCP", "tcp":
			return []string{"tcp"}
		}
	}
	return nil
}
