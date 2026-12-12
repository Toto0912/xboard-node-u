package model

import (
	"fmt"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/panel"
)

func NodeSpecFromPanel(nc *panel.NodeConfig) *NodeSpec {
	if nc == nil {
		return nil
	}

	var certCfg *config.CertConfig
	if nc.CertConfig != nil {
		certCfg = &config.CertConfig{
			CertMode:    nc.CertConfig.CertMode,
			Domain:      nc.CertConfig.Domain,
			Email:       nc.CertConfig.Email,
			DNSProvider: nc.CertConfig.DNSProvider,
			DNSEnv:      nc.CertConfig.DNSEnv,
			HTTPPort:    nc.CertConfig.HTTPPort,
			CertFile:    nc.CertConfig.CertFile,
			KeyFile:     nc.CertConfig.KeyFile,
			CertContent: nc.CertConfig.CertContent,
			KeyContent:  nc.CertConfig.KeyContent,
		}
	}

	var multiplex *MultiplexConfig
	if nc.Multiplex != nil {
		multiplex = &MultiplexConfig{
			Enabled:        nc.Multiplex.Enabled,
			Protocol:       nc.Multiplex.Protocol,
			MaxConnections: nc.Multiplex.MaxConnections,
			MinStreams:     nc.Multiplex.MinStreams,
			MaxStreams:     nc.Multiplex.MaxStreams,
			Padding:        nc.Multiplex.Padding,
		}
		if nc.Multiplex.Brutal != nil {
			multiplex.Brutal = &BrutalConfig{
				Enabled:  nc.Multiplex.Brutal.Enabled,
				UpMbps:   nc.Multiplex.Brutal.UpMbps,
				DownMbps: nc.Multiplex.Brutal.DownMbps,
			}
		}
	}

	routes := make([]RouteRule, 0, len(nc.Routes))
	for _, route := range nc.Routes {
		routes = append(routes, RouteRule{
			ID:          route.ID,
			Match:       cloneStringSlice(route.Match),
			Action:      route.Action,
			ActionValue: route.ActionValue,
		})
	}

	outbounds := make([]OutboundConfig, 0, len(nc.CustomOutbounds))
	for _, outbound := range nc.CustomOutbounds {
		outbounds = append(outbounds, OutboundConfig{
			Type:     outbound.Type,
			Extra:    cloneAnyMap(outbound.Extra),
			Tag:      outbound.Tag,
			Protocol: outbound.Protocol,
			Settings: cloneOutboundMap(outbound.Settings),
			ProxyTag: outbound.ProxyTag,
		})
	}

	customRouteRules := make([]CustomRouteRule, 0, len(nc.CustomRouteRules))
	for _, rule := range nc.CustomRouteRules {
		customRouteRules = append(customRouteRules, CustomRouteRule{
			Name:     rule.Name,
			Disabled: rule.Disabled,
			Match: RouteMatch{
				Domains:        cloneStringSlice(rule.Match.Domains),
				DomainSuffixes: cloneStringSlice(rule.Match.DomainSuffixes),
				IPCIDRs:        cloneStringSlice(rule.Match.IPCIDRs),
				Ports:          cloneStringSlice(rule.Match.Ports),
				Networks:       cloneStringSlice(rule.Match.Networks),
				SourceCIDRs:    cloneStringSlice(rule.Match.SourceCIDRs),
				SourcePorts:    cloneStringSlice(rule.Match.SourcePorts),
			},
			Action: RouteAction{
				Type:   rule.Action.Type,
				Target: rule.Action.Target,
			},
		})
	}

	return &NodeSpec{
		XrayFallback:        config.NormalizeFallbackTarget(string(nc.XrayFallback)),
		Protocol:            nc.Protocol,
		ListenIP:            nc.ListenIP,
		ServerPort:          nc.ServerPort,
		Network:             nc.Network,
		NetworkSettings:     cloneAnyMap(nc.NetworkSettings),
		Routes:              routes,
		KernelType:          nc.KernelType,
		KernelLogLevel:      nc.KernelLogLevel,
		CustomOutbounds:     outbounds,
		CustomRoutes:        cloneMapSlice(nc.CustomRoutes),
		CustomRouteRules:    customRouteRules,
		CertConfig:          certCfg,
		AutoTLS:             nc.AutoTLS,
		Domain:              nc.Domain,
		Cipher:              nc.Cipher,
		Plugin:              nc.Plugin,
		PluginOpt:           nc.PluginOpt,
		ServerKey:           nc.ServerKey,
		TLS:                 nc.TLS,
		Flow:                nc.Flow,
		Decryption:          nc.Decryption,
		TLSSettings:         cloneAnyMap(nc.TLSSettings),
		Host:                nc.Host,
		ServerName:          nc.ServerName,
		HY2Settings:         nc.HY2Settings.Clone(),
		Version:             nc.Version,
		UpMbps:              nc.UpMbps,
		DownMbps:            nc.DownMbps,
		Obfs:                nc.Obfs,
		ObfsPassword:        nc.ObfsPassword,
		CongestionControl:   nc.CongestionControl,
		PaddingScheme:       string(nc.PaddingScheme),
		Transport:           nc.Transport,
		TrafficPattern:      nc.TrafficPattern,
		Multiplex:           multiplex,
		AcceptProxyProtocol: nc.AcceptProxyProtocol,
	}
}

func NodeSpecFromPanelValidated(nc *panel.NodeConfig, kcfg config.KernelConfig) (*NodeSpec, error) {
	spec := NodeSpecFromPanel(nc)
	if err := ValidateNodeSpec(spec, kcfg); err != nil {
		return nil, err
	}
	if spec != nil {
		kind := kcfg.Type
		if kind == "" {
			kind = spec.KernelType
		}
		kind, _ = normalizeKernelType(kind) // Already checked by ValidateNodeSpec.
		if spec.Protocol == "shadowsocks" && strings.EqualFold(strings.TrimSpace(spec.Cipher), "2022-blake3-chacha20-poly1305") {
			return nil, fmt.Errorf("managed Shadowsocks multi-user inbounds support SS2022 AES-128-GCM and AES-256-GCM; %s cannot use SS2022 ChaCha20 with per-user credentials", kind)
		}
		if kind == "xray" {
			switch strings.ToLower(strings.TrimSpace(spec.Network)) {
			case "h2", "h3", "http", "quic":
				return nil, fmt.Errorf("panel transport %q is removed in Xray; migrate the node to an explicitly configured supported transport", spec.Network)
			}
		}
		if kind != "xray" {
			// Ignoring this for sing-box also prevents needless reloads when only
			// the Xray-only panel setting changes.
			spec.XrayFallback = ""
		} else {
			spec.XrayFallback = spec.PanelFallbackTarget()
		}
	}
	return spec, nil
}

func UserSpecsFromPanel(users []panel.User) []UserSpec {
	if users == nil {
		return nil
	}
	out := make([]UserSpec, 0, len(users))
	for _, user := range users {
		out = append(out, UserSpec{ID: user.ID, UUID: user.UUID, SpeedLimit: user.SpeedLimit, DeviceLimit: user.DeviceLimit})
	}
	return out
}
