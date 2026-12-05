package singbox

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/sagernet/sing-box/option"

	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

// The resolver phase runs before destination-IP rules. After one resolution the
// all-addresses condition matches, so subsequent resolvers cannot run again.
func installPanelResolvers(cfg M) {
	route := cfg["route"].(M)
	rules := route["rules"].([]M)
	dns, _ := cfg["dns"].(M)
	if dns == nil {
		dns = M{}
	}
	servers := kernel.MergeAppendList(nil, dns["servers"])
	used := map[string]bool{}
	for i, server := range servers {
		tag, _ := server["tag"].(string)
		if tag == "" {
			tag = strconv.Itoa(i)
		}
		used[tag] = true
	}
	unique := func(base string) string {
		tag := base
		for i := 1; used[tag]; i++ {
			tag = fmt.Sprintf("%s-%d", base, i)
		}
		used[tag] = true
		return tag
	}
	var ordered, addressRules []M
	byAddr := map[netip.AddrPort]string{}
	var addresses []netip.AddrPort
	for _, match := range rules {
		value, ok := match["xboard_resolver"].(string)
		if !ok {
			ordered = append(ordered, match)
			// Repeat only terminal decisions. A sniff, explicit resolve or route-options
			// action must run at its configured position exactly once.
			switch match["action"] {
			case nil, "route", "reject":
				if destinationAddressRule(match) {
					addressRules = append(addressRules, match)
				}
			}
			continue
		}
		delete(match, "xboard_resolver")
		addr, _ := resolverAddress(value) // validated by effectiveOptions before compilation
		tag := byAddr[addr]
		if tag == "" {
			if len(servers) == 0 {
				base := unique("local")
				servers = append(servers, M{"type": "local", "tag": base})
				if dns["final"] == nil {
					dns["final"] = base
				}
			}
			if len(servers) == 1 && route["default_domain_resolver"] == nil {
				// sing-box implicitly uses a sole transport for outbound hostnames.
				original, _ := servers[0]["tag"].(string)
				if original == "" {
					original = "0"
				}
				route["default_domain_resolver"] = original
			}
			hash := sha256.Sum256([]byte(addr.String()))
			tag = unique(fmt.Sprintf("xboard-dns-%x", hash[:8]))
			byAddr[addr] = tag
			addresses = append(addresses, addr)
		}
		ordered = append(ordered, M{"type": "logical", "mode": "and", "rules": []M{match, {"ip_cidr": []string{"0.0.0.0/0", "::/0"}, "invert": true}}, "action": "resolve", "server": tag, "timeout": "3s"})
		// Earlier address rules must also see the addresses produced by this resolver.
		ordered = append(ordered, addressRules...)
	}
	if len(addresses) > 0 {
		slices.SortFunc(addresses, netip.AddrPort.Compare)
		for _, addr := range addresses {
			servers = append(servers, M{"type": "udp", "tag": byAddr[addr], "server": addr.Addr().String(), "server_port": int(addr.Port())})
		}
		dns["servers"] = servers
		cfg["dns"] = dns
		route["rules"] = ordered
	}
}

// Revisit destination matchers after DNS, preserving their original priority.
func destinationAddressRule(rule M) bool {
	for _, key := range []string{"ip_cidr", "ip_is_private", "ip_version", "rule_set"} {
		if _, ok := rule[key]; ok {
			return true
		}
	}
	for _, child := range kernel.MergeAppendList(nil, rule["rules"]) {
		if destinationAddressRule(child) {
			return true
		}
	}
	return false
}

func resolverAddress(value string) (netip.AddrPort, error) {
	value = strings.TrimSpace(value)
	addr, err := netip.ParseAddrPort(value)
	if ip, e := netip.ParseAddr(value); e == nil {
		addr = netip.AddrPortFrom(ip, 53)
		err = nil
	}
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" {
		return netip.AddrPort{}, fmt.Errorf("invalid UDP DNS server %q", value)
	}
	return addr, nil
}

func (s *SingBox) effectiveOptions(ctx context.Context, n *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) (option.Options, error) {
	for _, r := range n.Routes {
		if r.Action != "resolve" {
			continue
		}
		if _, err := resolverAddress(r.ActionValue); err != nil {
			return option.Options{}, fmt.Errorf("DNS rule %d: %w", r.ID, err)
		}
		if len(r.Match) == 0 {
			return option.Options{}, fmt.Errorf("DNS rule %d needs a domain match", r.ID)
		}
		for _, raw := range r.Match {
			match := strings.TrimSpace(raw)
			tag, _, geo, valid := parseGeoRuleSet(match)
			if geo && valid && strings.HasPrefix(tag, "geosite-") {
				continue
			}
			d := strings.TrimPrefix(match, "*.")
			_, ipErr := netip.ParseAddr(d)
			if geo || d == "" || strings.ContainsAny(d, "/:* ") || ipErr == nil {
				return option.Options{}, fmt.Errorf("DNS rule %d requires a domain or GeoSite, got %q", r.ID, raw)
			}
		}
	}
	custom, err := kernel.LoadCustomConfig(s.cfg.CustomConfig)
	if err != nil {
		return option.Options{}, err
	}
	return parseOptions(ctx, buildWithCustom(s.cfg, n, users, tls, custom))
}
