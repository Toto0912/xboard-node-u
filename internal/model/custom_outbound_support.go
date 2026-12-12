package model

func OutboundSupportMatrix() map[string]KernelOutboundSupport {
	matrix := map[string]KernelOutboundSupport{
		"xray": {
			Protocols: []string{
				"direct", "freedom", "block", "blackhole", "dns", "loopback", "hysteria", "masque",
				"vmess",
				"vless",
				"trojan",
				"shadowsocks",
				"socks",
				"http",
				"wireguard",
			},
			Features: []string{
				"tag",
				"protocol",
				"settings",
				"proxy_tag",
			},
		},
		"singbox": {
			Protocols: []string{
				"vmess",
				"vless",
				"trojan",
				"shadowsocks",
				"socks",
				"http",
				"wireguard",
				"tuic",
				"hysteria2",
				"anytls",
				"mieru",
			},
			Features: []string{
				"tag",
				"protocol",
				"settings",
				"proxy_tag",
			},
		},
	}
	if HasNaiveOutbound {
		support := matrix["singbox"]
		support.Protocols = append(support.Protocols, "naive")
		matrix["singbox"] = support
	}
	return matrix
}

type KernelOutboundSupport struct {
	Protocols []string
	Features  []string
}
