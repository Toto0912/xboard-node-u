package model

import "github.com/cedar2025/xboard-node/internal/panel"

// ToPanel supports round-trip checks for the panel wire format.
func (n *NodeSpec) ToPanel() *panel.NodeConfig {
	if n == nil {
		return nil
	}

	var certCfg *panel.CertConfig
	if n.CertConfig != nil {
		certCfg = &panel.CertConfig{
			CertMode:    n.CertConfig.CertMode,
			Domain:      n.CertConfig.Domain,
			Email:       n.CertConfig.Email,
			DNSProvider: n.CertConfig.DNSProvider,
			DNSEnv:      n.CertConfig.DNSEnv,
			HTTPPort:    n.CertConfig.HTTPPort,
			CertFile:    n.CertConfig.CertFile,
			KeyFile:     n.CertConfig.KeyFile,
			CertContent: n.CertConfig.CertContent,
			KeyContent:  n.CertConfig.KeyContent,
		}
	}

	var multiplex *panel.MultiplexConfig
	if n.Multiplex != nil {
		multiplex = &panel.MultiplexConfig{
			Enabled:        n.Multiplex.Enabled,
			Protocol:       n.Multiplex.Protocol,
			MaxConnections: n.Multiplex.MaxConnections,
			MinStreams:     n.Multiplex.MinStreams,
			MaxStreams:     n.Multiplex.MaxStreams,
			Padding:        n.Multiplex.Padding,
		}
		if n.Multiplex.Brutal != nil {
			multiplex.Brutal = &panel.BrutalConfig{
				Enabled:  n.Multiplex.Brutal.Enabled,
				UpMbps:   n.Multiplex.Brutal.UpMbps,
				DownMbps: n.Multiplex.Brutal.DownMbps,
			}
		}
	}

	routes := make([]panel.RouteRule, 0, len(n.Routes))
	for _, route := range n.Routes {
		routes = append(routes, panel.RouteRule{
			ID:          route.ID,
			Match:       cloneStringSlice(route.Match),
			Action:      route.Action,
			ActionValue: route.ActionValue,
		})
	}

	outbounds := make([]panel.OutboundConfig, 0, len(n.CustomOutbounds))
	for _, outbound := range n.CustomOutbounds {
		outbounds = append(outbounds, panel.OutboundConfig{
			Type:     outbound.Type,
			Extra:    cloneAnyMap(outbound.Extra),
			Tag:      outbound.Tag,
			Protocol: outbound.Protocol,
			Settings: cloneOutboundMap(outbound.Settings),
			ProxyTag: outbound.ProxyTag,
		})
	}

	customRouteRules := make([]panel.CustomRouteRule, 0, len(n.CustomRouteRules))
	for _, rule := range n.CustomRouteRules {
		customRouteRules = append(customRouteRules, panel.CustomRouteRule{
			Name:     rule.Name,
			Disabled: rule.Disabled,
			Match: panel.RouteMatch{
				Domains:        cloneStringSlice(rule.Match.Domains),
				DomainSuffixes: cloneStringSlice(rule.Match.DomainSuffixes),
				IPCIDRs:        cloneStringSlice(rule.Match.IPCIDRs),
				Ports:          cloneStringSlice(rule.Match.Ports),
				Networks:       cloneStringSlice(rule.Match.Networks),
				SourceCIDRs:    cloneStringSlice(rule.Match.SourceCIDRs),
				SourcePorts:    cloneStringSlice(rule.Match.SourcePorts),
			},
			Action: panel.RouteAction{
				Type:   rule.Action.Type,
				Target: rule.Action.Target,
			},
		})
	}

	return &panel.NodeConfig{
		XrayFallback:        panel.OptionalFallbackTarget(n.XrayFallback),
		Protocol:            n.Protocol,
		ListenIP:            n.ListenIP,
		ServerPort:          n.ServerPort,
		Network:             n.Network,
		NetworkSettings:     cloneAnyMap(n.NetworkSettings),
		Routes:              routes,
		KernelType:          n.KernelType,
		KernelLogLevel:      n.KernelLogLevel,
		CustomOutbounds:     outbounds,
		CustomRoutes:        cloneMapSlice(n.CustomRoutes),
		CustomRouteRules:    customRouteRules,
		CertConfig:          certCfg,
		AutoTLS:             n.AutoTLS,
		Domain:              n.Domain,
		Cipher:              n.Cipher,
		Plugin:              n.Plugin,
		PluginOpt:           n.PluginOpt,
		ServerKey:           n.ServerKey,
		TLS:                 n.TLS,
		Flow:                n.Flow,
		Decryption:          n.Decryption,
		TLSSettings:         cloneAnyMap(n.TLSSettings),
		Host:                n.Host,
		ServerName:          n.ServerName,
		HY2Settings:         n.HY2Settings.Clone(),
		Version:             n.Version,
		UpMbps:              n.UpMbps,
		DownMbps:            n.DownMbps,
		Obfs:                n.Obfs,
		ObfsPassword:        n.ObfsPassword,
		CongestionControl:   n.CongestionControl,
		PaddingScheme:       panel.StringOrArray(n.PaddingScheme),
		Transport:           n.Transport,
		TrafficPattern:      n.TrafficPattern,
		Multiplex:           multiplex,
		AcceptProxyProtocol: n.AcceptProxyProtocol,
	}
}
