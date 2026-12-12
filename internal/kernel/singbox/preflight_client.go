package singbox

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"

	"github.com/gofrs/uuid/v5"
	boxtls "github.com/sagernet/sing-box/common/tls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-quic/hysteria"
)

// Mirror the conflict branch of dialer.NewDefault. A detour delegates
// dialing to another outbound and never constructs this default dialer.
func checkDefaultDialer(field string, d option.DialerOptions) error {
	if d.Detour != "" {
		return nil
	}
	bound := d.BindInterface != "" || d.Inet4BindAddress != nil || d.Inet6BindAddress != nil
	strategy := d.NetworkStrategy != nil || (len(d.NetworkType) > 0 && d.FallbackNetworkType == nil && d.FallbackDelay == 0)
	if (bound || d.TCPFastOpen) && strategy {
		return fmt.Errorf("%s: network_strategy/network_type conflicts with bind_interface, inet4_bind_address, inet6_bind_address or tcp_fast_open", field)
	}
	return nil
}

func checkRemoteDNS(field, kind string, remote *option.RemoteDNSServerOptions, raw any, unknownDir bool) error {
	addr := remote.DNSServerAddressOptions.Build()
	if addr.Port == 0 {
		switch kind {
		case C.DNSTypeTLS, C.DNSTypeQUIC:
			addr.Port = 853
		case C.DNSTypeHTTPS, C.DNSTypeHTTP3:
			addr.Port = 443
		default:
			addr.Port = 53
		}
	}
	if !addr.IsValid() {
		return fmt.Errorf("%s.server: invalid server address", field)
	}
	if err := checkDefaultDialer(field, remote.DialerOptions); err != nil {
		return err
	}
	if t, ok := raw.(option.OutboundTLSOptionsWrapper); ok {
		return checkClientTLS(field, remote.Server, t.TakeOutboundTLSOptions(), true, true, unknownDir)
	}
	return nil
}

// Resolve files once, on a private snapshot, with the same inline priority
// as the kernel. Never propagate native errors containing raw PEM data.
func checkClientTLS(field, server string, src *option.OutboundTLSOptions, implicit, allowEmptyName, unknownDir bool) error {
	if src == nil || (!src.Enabled && !implicit) {
		return nil
	}
	o := *src
	o.Enabled = true
	field += ".tls"
	for name, version := range map[string]string{"min_version": o.MinVersion, "max_version": o.MaxVersion} {
		if version != "" {
			if _, err := boxtls.ParseTLSVersion(version); err != nil {
				return fmt.Errorf("%s.%s: invalid TLS version", field, name)
			}
		}
	}
	read := func(name, path string, inline []string) ([]string, error) {
		if len(inline) > 0 || path == "" {
			return inline, nil
		}
		if unknownDir && !filepath.IsAbs(path) {
			return nil, fmt.Errorf("%s.%s %q requires a service working directory", field, name, path)
		}
		data, err := config.ReadRegularFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s.%s %q: %w", field, name, path, err)
		}
		return []string{string(data)}, nil
	}
	var err error
	if o.Certificate, err = read("certificate_path", o.CertificatePath, o.Certificate); err != nil {
		return err
	}
	if o.ClientCertificate, err = read("client_certificate_path", o.ClientCertificatePath, o.ClientCertificate); err != nil {
		return err
	}
	if o.ClientKey, err = read("client_key_path", o.ClientKeyPath, o.ClientKey); err != nil {
		return err
	}
	o.CertificatePath, o.ClientCertificatePath, o.ClientKeyPath = "", "", ""
	// ECH discovery and external ECH config files are not preview inputs.
	o.ECH = nil
	_, err = boxtls.NewClientWithOptions(boxtls.ClientOptions{Context: context.Background(), Logger: log.NewNOPFactory().Logger(), Options: o, ServerAddress: server, AllowEmptyServerName: allowEmptyName})
	if err != nil {
		if o.Engine != "" && o.Engine != C.TLSEngineGo {
			return fmt.Errorf("%s.engine: unsupported engine or incompatible client options", field)
		}
		return fmt.Errorf("%s: invalid server_name, certificate, client_certificate/client_key pair or TLS options", field)
	}
	return nil
}

// HTTP clients are lazy except for the configured default (or first client).
// HTTP names are local even when a panel supplies outbound tags.
type httpUse struct {
	field    string
	client   option.HTTPClientOptions
	download bool
	legacy   string
}

func activeHTTPClients(opts option.Options) ([]httpUse, error) {
	named := map[string]option.HTTPClientOptions{}
	def := ""
	if opts.Route != nil {
		def = opts.Route.DefaultHTTPClient
	}
	for i, c := range opts.HTTPClients {
		named[c.Tag] = c.Options()
		if i == 0 && def == "" {
			def = c.Tag
		}
	}
	var uses []httpUse
	add := func(u httpUse) error {
		if tag := u.client.Tag; tag != "" {
			client, ok := named[tag]
			if !ok {
				return fmt.Errorf("%s: HTTP client %q not found", u.field, tag)
			}
			u.field += " " + tag
			u.client = client
		}
		uses = append(uses, u)
		return nil
	}
	if def != "" {
		if err := add(httpUse{field: "route.default_http_client", client: option.HTTPClientOptions{Tag: def}}); err != nil {
			return nil, err
		}
	}
	for i, out := range opts.Outbounds {
		v, ok := out.Options.(*option.Hysteria2OutboundOptions)
		if !ok || v.Realm == nil || v.Realm.HTTPClient == nil || v.Realm.HTTPClient.IsEmpty() {
			continue
		}
		tag := out.Tag
		if tag == "" {
			tag = strconv.Itoa(i)
		}
		if err := add(httpUse{field: "outbound " + tag + ".realm.http_client", client: *v.Realm.HTTPClient}); err != nil {
			return nil, err
		}
	}
	if opts.Route == nil {
		return uses, nil
	}
	for _, set := range opts.Route.RuleSet {
		if set.Type != C.RuleSetTypeRemote {
			continue
		}
		remote := set.RemoteOptions
		u := httpUse{field: fmt.Sprintf("route.rule_set %v", set.Tag), download: true}
		if remote.HTTPClient != nil && !remote.HTTPClient.IsEmpty() {
			if remote.DownloadDetour != "" {
				return nil, fmt.Errorf("%s: http_client conflicts with download_detour", u.field)
			}
			u.client = *remote.HTTPClient
		} else if remote.DownloadDetour != "" {
			u.legacy = remote.DownloadDetour
		} else {
			u.client.Tag = def
		}
		if u.legacy == "" {
			u.field += ".http_client"
		}
		if err := add(u); err != nil {
			return nil, err
		}
	}
	return uses, nil
}

// Only inspect settings whose validity is independent of panel-generated tags.
func checkLocalClients(opts option.Options, unknownDir bool) ([]httpUse, error) {
	for i, out := range opts.Outbounds {
		tag := out.Tag
		if tag == "" {
			tag = strconv.Itoa(i)
		}
		if err := checkOutboundClient("outbound "+tag+" ("+out.Type+")", out, unknownDir); err != nil {
			return nil, err
		}
	}
	if opts.DNS != nil {
		for i, server := range opts.DNS.Servers {
			remote := remoteDNSOptions(server.Options)
			if remote == nil {
				continue
			}
			tag := server.Tag
			if tag == "" {
				tag = strconv.Itoa(i)
			}
			field := "dns.servers." + tag
			if err := checkRemoteDNS(field, server.Type, remote, server.Options, unknownDir); err != nil {
				return nil, err
			}
			if remote.Detour == "" && remote.ServerIsDomain() && (remote.DomainResolver == nil || remote.DomainResolver.Server == "") {
				return nil, fmt.Errorf("%s: domain server requires domain_resolver.server", field)
			}
		}
	}
	uses, err := activeHTTPClients(opts)
	if err != nil {
		return nil, err
	}
	for _, u := range uses {
		if u.legacy != "" {
			continue
		}
		c := u.client
		if !c.DefaultOutbound {
			if err := checkDefaultDialer(u.field, c.DialerOptions); err != nil {
				return nil, err
			}
		}
		switch c.Engine {
		case "", C.TLSEngineGo:
			if err := checkClientTLS(u.field, "", c.TLS, true, true, unknownDir); err != nil {
				return nil, err
			}
		case C.TLSEngineApple:
			if runtime.GOOS != "darwin" && runtime.GOOS != "ios" {
				return nil, fmt.Errorf("%s.engine: apple unavailable on %s", u.field, runtime.GOOS)
			}
		default:
			return nil, fmt.Errorf("%s.engine: unknown HTTP engine", u.field)
		}
	}
	return uses, nil
}

func checkOutboundClient(field string, out option.Outbound, unknownDir bool) error {
	var tls *option.OutboundTLSOptions
	if t, ok := out.Options.(option.OutboundTLSOptionsWrapper); ok {
		tls = t.TakeOutboundTLSOptions()
	}
	var server string
	if s, ok := out.Options.(option.ServerOptionsWrapper); ok {
		server = s.TakeServerOptions().Server
	}
	allowEmptyName := true
	switch out.Type {
	case C.TypeNaive:
		if !model.HasNaiveOutbound {
			return fmt.Errorf("%s: naive outbound is not included in this build (with_naive_outbound)", field)
		}
		fallthrough
	case C.TypeAnyTLS, C.TypeHysteria, C.TypeHysteria2, C.TypeTUIC, C.TypeShadowTLS:
		allowEmptyName = false
		if tls == nil || !tls.Enabled {
			return fmt.Errorf("%s.tls.enabled: %w", field, C.ErrTLSRequired)
		}
	}
	switch v := out.Options.(type) {
	case *option.AnyTLSOutboundOptions:
		if v.TCPFastOpen {
			return fmt.Errorf("%s: tcp_fast_open is not supported", field)
		}
	case *option.TUICOutboundOptions:
		if _, err := uuid.FromString(v.UUID); err != nil {
			return fmt.Errorf("%s.uuid: invalid TUIC UUID", field)
		}
		switch v.CongestionControl {
		case "", "cubic", "new_reno", "bbr":
		default:
			return fmt.Errorf("%s.congestion_control: unsupported TUIC algorithm", field)
		}
		if v.UDPOverStream && v.UDPRelayMode != "" {
			return fmt.Errorf("%s: udp_over_stream conflicts with udp_relay_mode", field)
		}
	case *option.HysteriaOutboundOptions:
		if !validHysteriaSpeed(v.Up.Value(), uint64(v.UpMbps)) {
			return fmt.Errorf("%s.up/up_mbps: missing or insufficient bandwidth", field)
		}
		if !validHysteriaSpeed(v.Down.Value(), uint64(v.DownMbps)) {
			return fmt.Errorf("%s.down/down_mbps: missing or insufficient bandwidth", field)
		}
		if err := checkHopPorts(field, v.ServerPorts); err != nil {
			return err
		}
	case *option.Hysteria2OutboundOptions:
		var err error
		server, err = checkHysteria2(field, v)
		if err != nil {
			return err
		}
	case *option.ShadowTLSOutboundOptions:
		if v.Version != 2 && tls.ECH != nil && tls.ECH.Enabled {
			return fmt.Errorf("%s: tls.ech requires version 2", field)
		}
		if v.Version == 0 || v.Version == 1 {
			effective := *tls
			effective.MinVersion, effective.MaxVersion = "1.2", "1.2"
			tls = &effective
		}
	case *option.URLTestOutboundOptions:
		return checkGroupTiming(field, v)
	case *option.DirectOutboundOptions:
		if v.Detour != "" {
			return fmt.Errorf("%s: direct does not support detour", field)
		}
		if v.ProxyProtocol != 0 {
			return fmt.Errorf("%s: direct does not support proxy_protocol", field)
		}
	}
	if d, ok := out.Options.(option.DialerOptionsWrapper); ok {
		if err := checkDefaultDialer(field, d.TakeDialerOptions()); err != nil {
			return err
		}
	}
	return checkClientTLS(field, server, tls, false, allowEmptyName, unknownDir)
}

// Match sing-box's bandwidth precedence and sing-quic's effective minimum.
func validHysteriaSpeed(speed, mbps uint64) bool {
	if speed == 0 {
		speed = mbps * hysteria.MbpsToBps
	}
	return speed >= hysteria.MinSpeedBPS
}

func checkHopPorts(field string, ports []string) error {
	if _, err := hysteria.ParsePorts(ports); err != nil {
		return fmt.Errorf("%s.server_ports: invalid port range", field)
	}
	return nil
}

func checkHysteria2(field string, v *option.Hysteria2OutboundOptions) (string, error) {
	if o := v.Obfs; o != nil {
		if o.Password == "" {
			return "", fmt.Errorf("%s: missing obfs.password", field)
		}
		if o.Type == "gecko" {
			// Unexported defaults and wire limit in sing-quic/hysteria2.
			lo, hi := o.GeckoOptions.MinPacketSize, o.GeckoOptions.MaxPacketSize
			if lo == 0 {
				lo = 512
			}
			if hi == 0 {
				hi = 1200
			}
			if lo < 1 || lo > hi || hi > 2048 {
				return "", fmt.Errorf("%s.obfs: invalid min_packet_size/max_packet_size", field)
			}
		}
	}
	r := v.Realm
	if r == nil {
		return v.Server, checkHopPorts(field, v.ServerPorts)
	}
	if v.Server != "" || v.ServerPort != 0 || len(v.ServerPorts) > 0 {
		return "", fmt.Errorf("%s.realm conflicts with server, server_port or server_ports", field)
	}
	u, err := url.Parse(r.ServerURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("%s.realm.server_url: invalid URL or missing host", field)
	}
	switch r.IPVersion {
	case 0, 4:
	case 6:
		if r.PortMapping != nil && r.PortMapping.Enabled {
			return "", fmt.Errorf("%s.realm.port_mapping conflicts with IPv6", field)
		}
	default:
		return "", fmt.Errorf("%s.realm.ip_version: expected 0, 4 or 6", field)
	}
	return u.Hostname(), nil
}
