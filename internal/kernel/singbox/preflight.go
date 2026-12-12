package singbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route/rule"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

// CheckCustomConfig resolves only inputs known before service startup.
func CheckCustomConfig(cfg config.KernelConfig, custom M, standalone *config.StandaloneNodeConfig, unknownWorkingDir bool) error {
	spec := &model.NodeSpec{Protocol: "socks", ServerPort: 1}
	if standalone != nil {
		spec = model.NodeSpecFromStandalone(&config.Config{Kernel: cfg, Standalone: &config.StandaloneConfig{Enabled: true, Node: *standalone}})
	}
	ctx := include.Context(context.Background())
	built := buildWithCustom(cfg, spec, nil, kernel.TLSCert{}, custom)
	delete(built, "inbounds") // Credentials and generated certificates are startup inputs.
	opts, err := parseOptions(ctx, built)
	if err != nil {
		return err
	}
	clients, err := checkLocalClients(opts, unknownWorkingDir)
	if err != nil {
		return err
	}
	if standalone != nil {
		if err := checkRuleReferences(built, opts, clients); err != nil {
			return err
		}
		if err := checkDefaultTags(opts); err != nil {
			return err
		}
	}
	if opts.Route == nil {
		return nil
	}
	for _, set := range opts.Route.RuleSet {
		if set.Type != C.RuleSetTypeLocal {
			continue
		}
		for _, tag := range set.Tag {
			path := strings.ReplaceAll(set.LocalOptions.Path, C.RuleSetTagPlaceholder, tag)
			if unknownWorkingDir && !filepath.IsAbs(path) {
				return fmt.Errorf("cannot resolve local rule-set %q (%s) without a service working directory", tag, path)
			}
			info, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("local rule-set %q: %w", tag, err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("local rule-set %q: %q is not a regular file", tag, path)
			}
			// Construction parses source/SRS and compiles headless rules. The
			// router registers watchers only on full startup or routing replacement.
			local, err := rule.NewLocalRuleSet(ctx, nil, tag, set)
			if err != nil {
				return fmt.Errorf("local rule-set %q (%s): %w", tag, path, err)
			}
			if err := local.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkGroupTiming(tag string, group *option.URLTestOutboundOptions) error {
	interval, idle := time.Duration(group.Interval), time.Duration(group.IdleTimeout)
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if idle == 0 {
		idle = C.DefaultURLTestIdleTimeout
	}
	if interval > idle {
		return fmt.Errorf("urltest %q interval %s exceeds idle_timeout %s", tag, interval, idle)
	}
	return nil
}

func remoteDNSOptions(value any) *option.RemoteDNSServerOptions {
	switch v := value.(type) {
	case *option.RemoteDNSServerOptions:
		return v
	case *option.RemoteTLSDNSServerOptions:
		return &v.RemoteDNSServerOptions
	case *option.RemoteHTTPSDNSServerOptions:
		return &v.RemoteDNSServerOptions
	}
	return nil
}

func checkDefaultTags(opts option.Options) error {
	tagAt := func(tag string, i int) string {
		if tag == "" {
			return strconv.Itoa(i)
		}
		return tag
	}
	if opts.DNS != nil && opts.DNS.Final != "" {
		found := false
		for i, s := range opts.DNS.Servers {
			if tagAt(s.Tag, i) == opts.DNS.Final {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("dns.final: default DNS server not found: %s", opts.DNS.Final)
		}
	}
	if opts.Route != nil && opts.Route.Final != "" {
		for i, out := range opts.Outbounds {
			if tagAt(out.Tag, i) == opts.Route.Final {
				return nil
			}
		}
		for i, endpoint := range opts.Endpoints {
			if tagAt(endpoint.Tag, i) == opts.Route.Final {
				return nil
			}
		}
		return fmt.Errorf("route.final: default outbound not found: %s", opts.Route.Final)
	}
	return nil
}

// Inspect the merged options, including generated and implicit tags, without
// constructing a live router (which would open caches and remote rule sets).
func checkRuleReferences(built M, opts option.Options, clients []httpUse) error {
	raw, err := json.Marshal(built)
	if err != nil {
		return err
	}
	var root M
	if err = json.Unmarshal(raw, &root); err != nil {
		return err
	}
	objects := func(v any) []M {
		list, _ := v.([]any)
		var out []M
		for _, x := range list {
			if m, ok := x.(M); ok {
				out = append(out, m)
			}
		}
		return out
	}
	names := func(v any) []string {
		switch x := v.(type) {
		case string:
			if x != "" {
				return []string{x}
			}
		case []any:
			var out []string
			for _, s := range x {
				if name, ok := s.(string); ok {
					out = append(out, name)
				}
			}
			return out
		}
		return nil
	}
	dns, _ := root["dns"].(M)
	route, _ := root["route"].(M)
	outTags, dnsTags, setTags := map[string]bool{}, map[string]bool{}, map[string]bool{}
	register := func(entries any, tags map[string]bool, kind string, implicit bool) error {
		for i, m := range objects(entries) {
			labels := names(m["tag"])
			if implicit && len(labels) == 0 {
				labels = []string{strconv.Itoa(i)}
			}
			for _, label := range labels {
				if tags[label] {
					return fmt.Errorf("duplicate %s tag: %s", kind, label)
				}
				tags[label] = true
			}
		}
		return nil
	}
	if err := register(root["outbounds"], outTags, "outbound", true); err != nil {
		return err
	}
	if err := register(root["endpoints"], outTags, "endpoint", true); err != nil {
		return err
	}
	if err := register(dns["servers"], dnsTags, "DNS server", true); err != nil {
		return err
	}
	if err := register(route["rule_set"], setTags, "rule-set", false); err != nil {
		return err
	}
	check := func(v any, tags map[string]bool, kind string) error {
		for _, tag := range names(v) {
			if !tags[tag] {
				return fmt.Errorf("%s not found: %s", kind, tag)
			}
		}
		return nil
	}
	var rules func(any, bool) error
	rules = func(entries any, isDNS bool) error {
		for _, r := range objects(entries) {
			if err := check(r["server"], dnsTags, "DNS server"); err != nil {
				return err
			}
			if !isDNS {
				if err := check(r["outbound"], outTags, "outbound"); err != nil {
					return err
				}
			}
			if err := check(r["rule_set"], setTags, "rule-set"); err != nil {
				return err
			}
			if err := rules(r["rules"], isDNS); err != nil {
				return err
			}
		}
		return nil
	}
	httpTags := map[string]bool{}
	if err := register(root["http_clients"], httpTags, "HTTP client", false); err != nil {
		return err
	}
	resolver := func(value any) any {
		if obj, ok := value.(M); ok {
			return obj["server"]
		}
		return value
	}
	if err := check(resolver(route["default_domain_resolver"]), dnsTags, "route.default_domain_resolver"); err != nil {
		return err
	}
	tagAt := func(obj M, i int) string {
		if tag, _ := obj["tag"].(string); tag != "" {
			return tag
		}
		return strconv.Itoa(i)
	}
	// Match protocol/direct.NewOutbound after it sets UDPFragmentDefault.
	emptyDirect := map[string]bool{}
	for i, out := range opts.Outbounds {
		tag := out.Tag
		if tag == "" {
			tag = strconv.Itoa(i)
		}
		if direct, ok := out.Options.(*option.DirectOutboundOptions); ok {
			dial := direct.DialerOptions
			dial.UDPFragmentDefault = false
			emptyDirect[tag] = reflect.DeepEqual(dial, option.DialerOptions{})
		}
	}
	checkDial := func(tag, field string) error {
		if emptyDirect[tag] {
			return fmt.Errorf("%s: detour to empty direct outbound %q", field, tag)
		}
		return check(tag, outTags, field)
	}
	for _, use := range clients {
		if use.legacy != "" {
			// The legacy download path sets DisableEmptyDirectCheck.
			if err := check(use.legacy, outTags, use.field+".download_detour"); err != nil {
				return err
			}
			continue
		}
		if r := use.client.DomainResolver; r != nil {
			if err := check(r.Server, dnsTags, use.field+".domain_resolver"); err != nil {
				return err
			}
		}
		if use.download {
			if err := checkDial(use.client.Detour, use.field+".detour"); err != nil {
				return err
			}
		}
	}
	dnsDeps := map[string][]string{}
	for i, server := range objects(dns["servers"]) {
		ref := resolver(server["domain_resolver"])
		if err := check(ref, dnsTags, "dns.servers.domain_resolver"); err != nil {
			return err
		}
		if remote := remoteDNSOptions(opts.DNS.Servers[i].Options); remote != nil {
			field := "dns.servers." + tagAt(server, i)
			if err := checkDial(remote.Detour, field+".detour"); err != nil {
				return err
			}
		} else if err := check(server["detour"], outTags, "dns.servers.detour"); err != nil {
			return err
		}
		dnsDeps[tagAt(server, i)] = names(ref)
	}
	if err := checkDependencyCycles("DNS", dnsDeps); err != nil {
		return err
	}
	outboundDeps := map[string][]string{}
	for _, section := range []string{"outbounds", "endpoints"} {
		for i, out := range objects(root[section]) {
			members := names(out["outbounds"])
			if out["type"] == "selector" || out["type"] == "urltest" {
				if len(members) == 0 {
					return fmt.Errorf("%s %q outbounds: missing tags", out["type"], tagAt(out, i))
				}
				seen := map[string]bool{}
				for _, tag := range members {
					if seen[tag] {
						return fmt.Errorf("%s %q outbounds: duplicate tag %q", out["type"], tagAt(out, i), tag)
					}
					seen[tag] = true
				}
			}
			if err := check(out["outbounds"], outTags, "outbound member"); err != nil {
				return err
			}
			if def, _ := out["default"].(string); out["type"] == "selector" && def != "" && !slices.Contains(members, def) {
				return fmt.Errorf("selector.default %q is not a member of %s", def, tagAt(out, i))
			}
			if err := check(out["detour"], outTags, "outbound detour"); err != nil {
				return err
			}
			if err := check(resolver(out["domain_resolver"]), dnsTags, "outbound.domain_resolver"); err != nil {
				return err
			}
			outboundDeps[tagAt(out, i)] = append(members, names(out["detour"])...)
		}
	}
	if err := checkDependencyCycles("outbound", outboundDeps); err != nil {
		return err
	}
	if err := rules(route["rules"], false); err != nil {
		return err
	}
	return rules(dns["rules"], true)
}

func checkDependencyCycles(kind string, deps map[string][]string) error {
	const (
		visiting = 1
		done     = 2
	)
	state := make(map[string]int)
	var walk func(string) error
	walk = func(tag string) error {
		switch state[tag] {
		case visiting:
			return fmt.Errorf("%s dependency cycle at %q", kind, tag)
		case done:
			return nil
		}
		state[tag] = visiting
		for _, dep := range deps[tag] {
			if err := walk(dep); err != nil {
				return err
			}
		}
		state[tag] = done
		return nil
	}
	for tag := range deps {
		if err := walk(tag); err != nil {
			return err
		}
	}
	return nil
}
