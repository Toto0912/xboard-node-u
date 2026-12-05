package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/proxy"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/download"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
	"github.com/sagernet/sing-box/common/srs"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
)

func buildTestSRS(t *testing.T, rule option.DefaultHeadlessRule) []byte {
	t.Helper()
	var buf bytes.Buffer
	plain := option.PlainRuleSet{
		Rules: []option.HeadlessRule{
			{
				Type:           C.RuleTypeDefault,
				DefaultOptions: rule,
			},
		},
	}
	if err := srs.Write(&buf, plain, C.RuleSetVersionCurrent); err != nil {
		t.Fatalf("write srs: %v", err)
	}
	return buf.Bytes()
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestSingBox_PanelGeoRuleSetDownloadAndCache(t *testing.T) {
	siteSRS := buildTestSRS(t, option.DefaultHeadlessRule{
		DomainSuffix: []string{"ads.blocked.test"},
	})
	ipSRS := buildTestSRS(t, option.DefaultHeadlessRule{
		IPCIDR: []string{"198.51.100.0/24"},
	})

	var siteHits, ipHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/geosite-testads.srs":
			siteHits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(siteSRS)
		case "/geoip-testcn.srs":
			ipHits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(ipSRS)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origSite := sagerNetGeoSiteRuleSetBaseURL
	origIP := sagerNetGeoIPRuleSetBaseURL
	baseURL := srv.URL + "/"
	sagerNetGeoSiteRuleSetBaseURL = baseURL
	sagerNetGeoIPRuleSetBaseURL = baseURL
	t.Cleanup(func() {
		sagerNetGeoSiteRuleSetBaseURL = origSite
		sagerNetGeoIPRuleSetBaseURL = origIP
	})

	// Nested non-existent ConfigDir ensures cache_file parent directory creation works.
	configDir := filepath.Join(t.TempDir(), "nested", "node-1")
	kcfg := config.KernelConfig{
		Type:      "singbox",
		ConfigDir: configDir,
		LogLevel:  "error",
	}
	nc := model.NodeSpecFromPanel(&panel.NodeConfig{
		Protocol:   "shadowsocks",
		ListenIP:   "127.0.0.1",
		ServerPort: freeTCPPort(t),
		Cipher:     "aes-128-gcm",
		Routes: []panel.RouteRule{
			{ID: 1, Match: []string{"geosite:testads", "geoip:testcn"}, Action: "block"},
		},
	})

	nc.Protocol = "socks"
	origin := ruleEchoProxy(t, nc)
	sb := New(kcfg)
	sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, srv.Client().Transport)
	}
	if err := sb.Start(nc, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatalf("first Start() failed: %v", err)
	}
	t.Cleanup(sb.Stop)
	if siteHits.Load() == 0 || ipHits.Load() == 0 {
		sb.Stop()
		t.Fatalf("expected remote rule_set downloads, got siteHits=%d ipHits=%d", siteHits.Load(), ipHits.Load())
	}
	checkTraffic := func() {
		t.Helper()
		for _, host := range []string{"ads.blocked.test", "198.51.100.7", "allow.example"} {
			ruleProbe(t, nc, origin, host, host == "allow.example")
		}
	}
	checkTraffic()
	cachePath := filepath.Join(configDir, "cache.db")
	if info, err := os.Stat(cachePath); err != nil || info.Size() == 0 {
		sb.Stop()
		t.Fatalf("expected non-empty cache.db at %s, err=%v", cachePath, err)
	}
	sb.Stop()

	// Shut down HTTP server and verify restart succeeds from persisted cache.db.
	srv.Close()
	nc.ServerPort = freeTCPPort(t)
	sb2 := New(kcfg)
	sb2.publicClient = sb.publicClient
	if err := sb2.Start(nc, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatalf("second Start() from cache.db failed: %v", err)
	}
	defer sb2.Stop()
	checkTraffic()
}

// The HTTP CONNECT outbound echoes application bytes without resolving the
// requested host. A blocked route must never reach this outbound.
func ruleEchoProxy(t *testing.T, node *model.NodeSpec) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		hits.Add(1)
		fmt.Fprint(rw, "HTTP/1.1 200 Connection established\r\n\r\n")
		rw.Flush()
		io.Copy(conn, rw.Reader)
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)
	node.CustomOutbounds = []model.OutboundConfig{{Tag: "echo", Type: "http", Extra: M{"server": "127.0.0.1", "server_port": addr.Port}}}
	node.Routes = append(node.Routes, model.RouteRule{Match: []string{"allow.example", "allowed.example", "old.example", "new.example", "mirror.example", "example.test", "ads.blocked.test", "198.51.100.0/24"}, Action: "proxy", ActionValue: "echo"})
	return &hits
}

func ruleDial(node *model.NodeSpec, host string) (net.Conn, error) {
	d, err := proxy.SOCKS5("tcp", net.JoinHostPort(node.ListenIP, strconv.Itoa(node.ServerPort)), &proxy.Auth{User: testUsers[0].UUID, Password: testUsers[0].UUID}, &net.Dialer{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return d.(proxy.ContextDialer).DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
}

func ruleEcho(conn net.Conn) error {
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		return err
	}
	var data [4]byte
	if _, err := io.ReadFull(conn, data[:]); err != nil {
		return err
	}
	if string(data[:]) != "ping" {
		return fmt.Errorf("unexpected echo %q", data)
	}
	return nil
}

func ruleProbe(t *testing.T, node *model.NodeSpec, origin *atomic.Int32, host string, allow bool) {
	t.Helper()
	before := origin.Load()
	conn, err := ruleDial(node, host)
	if err == nil {
		defer conn.Close()
		err = ruleEcho(conn)
	}
	if (err == nil) != allow || (!allow && origin.Load() != before) {
		t.Fatalf("host %s: allow=%v echo=%v outbound hits %d -> %d", host, allow, err, before, origin.Load())
	}
}

func TestPanelPrivateAndMirrorTags(t *testing.T) {
	payload := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"mirror.example"}})
	var paths []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Write(payload)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name  string
		tags  any
		wants []string
	}{
		{"private", nil, nil},
		{"single", "geoip-cn", []string{"/geoip-cn.srs"}},
		{"array-one", []string{"geoip-cn"}, []string{"/geoip-cn.srs"}},
		{"array-two", []string{"geoip-cn", "geoip-us"}, []string{"/geoip-cn.srs", "/geoip-us.srs"}},
		{"private-override", "geoip-private", []string{"/geoip-private.srs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			paths = nil
			mu.Unlock()
			cfg := config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"}
			match := []string{" GEOIP:Private "}
			if tc.tags != nil {
				cfg.CustomConfig = filepath.Join(cfg.ConfigDir, "custom.json")
				data, _ := json.Marshal(M{"route": M{"rule_set": []M{{"tag": tc.tags, "type": "remote", "format": "binary", "url": server.URL + "/{tag}.srs"}}}})
				if err := os.WriteFile(cfg.CustomConfig, data, 0600); err != nil {
					t.Fatal(err)
				}
				if tc.name != "private-override" {
					match = append(match, "geoip:cn", "example.test", "geosite:extra")
				}
			}
			n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: match, Action: "block"}}}
			origin := ruleEchoProxy(t, n)
			route := buildConfig(cfg, n, testUsers, kernel.TLSCert{})["route"].(M)
			private := false
			for _, r := range route["rules"].([]M) {
				if r["ip_is_private"] == true && r["outbound"] == "block" {
					private = true
				}
			}
			if private != (tc.name != "private-override") {
				t.Fatalf("private rule: %+v", route)
			}
			sb := New(cfg)
			var official atomic.Int32
			sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
				return download.Client(timeout, ruleRoundTrip(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != sagerNetGeoSiteRuleSetBaseURL+"geosite-extra.srs" {
						return nil, fmt.Errorf("unexpected official URL %s", r.URL)
					}
					official.Add(1)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(payload)), Header: make(http.Header)}, nil
				}))
			}
			if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
				t.Fatal(err)
			}
			defer sb.Stop()
			wantOfficial := int32(0)
			if tc.tags != nil {
				if tc.name != "private-override" {
					wantOfficial = 1
					ruleProbe(t, n, origin, "example.test", false)
				}
				ruleProbe(t, n, origin, "mirror.example", false)
			}
			ruleProbe(t, n, origin, "allow.example", true)
			mu.Lock()
			defer mu.Unlock()
			sort.Strings(paths)
			if !slices.Equal(paths, tc.wants) || official.Load() != wantOfficial {
				t.Fatalf("requests %v plus %d official", paths, official.Load())
			}
		})
	}
}

type ruleRoundTrip func(*http.Request) (*http.Response, error)

func (f ruleRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPanelRuleSetReloadPreflight(t *testing.T) {
	oldSRS := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"old.example"}})
	newSRS := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"new.example"}})
	var mode atomic.Int32
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/geosite-old.srs" {
			w.Write(oldSRS)
			return
		}
		requests.Add(1)
		switch mode.Load() {
		case 0:
			http.NotFound(w, r)
		case 1:
			w.Write([]byte("bad srs"))
		case 2:
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 3:
			w.Header().Set("Location", "http://127.0.0.1/")
			w.WriteHeader(http.StatusFound)
		case 4:
			w.Header().Set("Content-Length", "268435457")
			w.WriteHeader(200)
		default:
			w.Write(newSRS)
		}
	}))
	defer server.Close()
	old := sagerNetGeoSiteRuleSetBaseURL
	sagerNetGeoSiteRuleSetBaseURL = server.URL + "/"
	defer func() { sagerNetGeoSiteRuleSetBaseURL = old }()
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"geosite:old"}, Action: "block"}}}
	origin := ruleEchoProxy(t, n)
	sb := New(config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"})
	sb.ruleSetTimeout = 500 * time.Millisecond
	sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, server.Client().Transport)
	}
	next := *n
	next.Routes = slices.Clone(n.Routes)
	next.Routes[0].Match = []string{"geosite:old", "geosite:new"}
	if err := sb.Start(&next, testUsers, kernel.TLSCert{}); err == nil || !strings.Contains(err.Error(), "geosite-new") {
		t.Fatalf("cold start error: %v", err)
	}
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	live, err := ruleDial(n, "allowed.example")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err = ruleEcho(live); err != nil {
		t.Fatal(err)
	}
	for i, reason := range []string{"404", "bad srs", "timeout", "HTTPS", "byte limit"} {
		mode.Store(int32(i))
		start := time.Now()
		err := sb.Reload(&next, testUsers, kernel.TLSCert{})
		if !errors.Is(err, kernel.ErrResourcePreparation) || time.Since(start) > 3*time.Second {
			t.Fatalf("%s: %v", reason, err)
		}
		if err := ruleEcho(live); err != nil {
			t.Fatalf("%s closed old connection: %v", reason, err)
		}
		ruleProbe(t, n, origin, "old.example", false)
		ruleProbe(t, n, origin, "new.example", true)
	}
	mode.Store(5)
	before := requests.Load()
	if err := sb.Reload(&next, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != before+1 {
		t.Fatalf("new resource downloaded %d times", requests.Load()-before)
	}
	ruleProbe(t, &next, origin, "new.example", false)
	ruleProbe(t, &next, origin, "allow.example", true)
}

// Same tag, different URL: a valid old cache must not satisfy the new source.
// The mirror's periodic refresh must also keep serving its last good contents.
func TestPanelRuleSetSourceChangeAndBackgroundRefresh(t *testing.T) {
	old := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"old.example"}})
	next := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"new.example"}})
	var mode atomic.Int32
	var misses atomic.Int32
	started := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			w.Write(old)
			return
		}
		switch mode.Load() {
		case 0:
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case 1:
			w.Write(old)
		case 2:
			misses.Add(1)
			w.Header().Set("Location", "http://127.0.0.1/")
			w.WriteHeader(http.StatusFound)
		case 3:
			w.Write(next)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	cfg := config.KernelConfig{ConfigDir: dir, CustomConfig: filepath.Join(dir, "source.json"), LogLevel: "error"}
	writeConfig := func(path string) {
		data, err := json.Marshal(M{"route": M{"rule_set": []M{{"type": "remote", "tag": "geosite-site", "format": "binary", "url": server.URL + path, "update_interval": "100ms"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(cfg.CustomConfig, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("/old")
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"geosite:site"}, Action: "block"}}}
	hits := ruleEchoProxy(t, n)
	sb := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sb.SetResourceContext(ctx)
	sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, server.Client().Transport)
	}
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	writeConfig("/changed")
	done := make(chan error, 1)
	go func() { done <- sb.Reload(n, testUsers, kernel.TLSCert{}) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("changed URL not fetched")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !errors.Is(err, kernel.ErrResourcePreparation) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("download did not cancel")
	}
	ruleProbe(t, n, hits, "old.example", false)
	ruleProbe(t, n, hits, "new.example", true)
	sb.SetResourceContext(context.Background())
	mode.Store(1)
	if err := sb.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	mode.Store(2)
	until := time.Now().Add(5 * time.Second)
	for misses.Load() < 2 && time.Now().Before(until) {
		time.Sleep(20 * time.Millisecond)
	}
	if misses.Load() < 2 {
		t.Fatal("background refresh did not retry")
	}
	ruleProbe(t, n, hits, "old.example", false)
	ruleProbe(t, n, hits, "new.example", true)
	mode.Store(3)
	until = time.Now().Add(5 * time.Second)
	for {
		conn, err := ruleDial(n, "old.example")
		if err == nil {
			err = ruleEcho(conn)
			conn.Close()
		}
		if err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("background refresh did not install recovered set")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ruleProbe(t, n, hits, "new.example", false)
}

func TestPanelRuleSetChunkedResponseLimit(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		w.Write(make([]byte, 8192))
	}))
	defer server.Close()
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"geosite:large"}, Action: "block"}}}
	cfg := config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"}
	sb := New(cfg)
	cfg.CustomConfig = filepath.Join(cfg.ConfigDir, "custom.json")
	data, err := json.Marshal(M{"route": M{"rule_set": []M{{"type": "remote", "format": "binary", "tag": "geosite-large", "url": server.URL}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg.CustomConfig, data, 0600); err != nil {
		t.Fatal(err)
	}
	opts, err := parseOptions(include.Context(context.Background()), buildConfig(cfg, n, testUsers, kernel.TLSCert{}))
	if err != nil {
		t.Fatal(err)
	}
	policy := sb.downloadPolicy(n, opts)
	productionClient := policy.Client
	policy.Client = func(tag, url string, _ http.RoundTripper) (*http.Client, int64) {
		client, limit := productionClient(tag, url, server.Client().Transport)
		if limit != 256<<20 {
			t.Errorf("limit=%d", limit)
		}
		return client, 4096
	}
	defer sb.Stop()
	err = sb.startOptions(context.Background(), n, testUsers, kernel.TLSCert{}, opts, policy)
	if err == nil || !strings.Contains(err.Error(), "exceeds byte limit 4096") {
		t.Fatalf("chunked download: %v", err)
	}
}

func TestLocalRemoteAndCandidateDownloadOutbound(t *testing.T) {
	content := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"new.example"}})
	var healthy atomic.Bool
	var hits atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			http.NotFound(w, r)
			return
		}
		w.Write(content)
	}))
	defer mirror.Close()
	var tunnels atomic.Int32
	detour := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		if r.Method != "CONNECT" || r.Host != "mirror.invalid:80" {
			http.Error(w, "wrong target", 400)
			return
		}
		dst, err := net.Dial("tcp", mirror.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer dst.Close()
		client, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		fmt.Fprint(buf, "HTTP/1.1 200 OK\r\n\r\n")
		buf.Flush()
		go io.Copy(dst, buf.Reader)
		io.Copy(client, dst)
	}))
	defer detour.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "custom.json")
	write := func(v M) {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := M{"route": M{"rules": []M{{"domain_suffix": []string{"old.example"}, "outbound": "block"}}}}
	write(old)
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	origin := ruleEchoProxy(t, n)
	sb := New(config.KernelConfig{ConfigDir: dir, CustomConfig: path, LogLevel: "error"})
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	live, err := ruleDial(n, "allow.example")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	def := M{"type": "remote", "format": "binary", "tag": "only-local", "url": mirror.URL}
	cfg := M{"route": M{"rule_set": []M{def}, "rules": []M{{"rule_set": "only-local", "outbound": "block"}}}}
	write(cfg)
	if err = sb.Reload(n, testUsers, kernel.TLSCert{}); !errors.Is(err, kernel.ErrResourcePreparation) {
		t.Fatal(err)
	}
	if err := ruleEcho(live); err != nil {
		t.Fatal(err)
	}
	ruleProbe(t, n, origin, "old.example", false)
	healthy.Store(true)
	def["url"] = "http://mirror.invalid/only-local.srs"
	def["http_client"] = "via-mirror"
	cfg["http_clients"] = []M{{"tag": "via-mirror", "detour": "new-out"}}
	cfg["outbounds"] = []M{{"type": "http", "tag": "new-out", "server": "127.0.0.1", "server_port": detour.Listener.Addr().(*net.TCPAddr).Port}}
	write(cfg)
	before := hits.Load()
	if err = sb.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if tunnels.Load() != 1 || hits.Load() != before+1 {
		t.Fatalf("detour=%d fetch=%d", tunnels.Load(), hits.Load()-before)
	}
	ruleProbe(t, n, origin, "new.example", false)
	ruleProbe(t, n, origin, "old.example", true)
	// A failing listener forces rollback after the file has already changed.
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	modified := *n
	modified.ServerPort = busy.Addr().(*net.TCPAddr).Port
	write(old)
	if err = sb.Reload(&modified, testUsers, kernel.TLSCert{}); err == nil {
		t.Fatal("expected bind failure")
	}
	ruleProbe(t, n, origin, "new.example", false)
	ruleProbe(t, n, origin, "old.example", true)
}

func TestQueuedRoutingChangesKeepLatest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	payload := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"new.example"}})
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			w.Write(payload)
		case <-r.Context().Done():
		}
	}))
	defer mirror.Close()
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	hits := ruleEchoProxy(t, n)
	sb := New(config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"})
	sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, ruleRoundTrip(func(req *http.Request) (*http.Response, error) {
			request := req.Clone(req.Context())
			base := mirror.URL
			other, _ := http.NewRequest("GET", base, nil)
			request.URL = other.URL
			return mirror.Client().Transport.RoundTrip(request)
		}))
	}
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	if _, err := os.Stat(filepath.Join(sb.cfg.ConfigDir, "cache.db")); !os.IsNotExist(err) {
		t.Fatalf("routing without remote resources opened cache: %v", err)
	}
	live, err := ruleDial(n, "allow.example")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	first, second := *n, *n
	first.Routes = append([]model.RouteRule{{Match: []string{"geosite:test"}, Action: "block"}}, n.Routes...)
	second.Routes = append([]model.RouteRule{{Match: []string{"old.example"}, Action: "block"}}, n.Routes...)
	done := make(chan error, 2)
	go func() { done <- sb.Reload(&first, testUsers, kernel.TLSCert{}) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("cold request missing")
	}
	go func() { done <- sb.Reload(&second, testUsers, kernel.TLSCert{}) }()
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 5 {
				c, e := ruleDial(n, "allow.example")
				if e == nil {
					e = ruleEcho(c)
					c.Close()
				}
				if e != nil {
					t.Errorf("incomplete routing generation: %v", e)
					return
				}
			}
		}()
	}
	cancelled := 0
	for range 2 {
		select {
		case e := <-done:
			if errors.Is(e, context.Canceled) {
				cancelled++
			} else if e != nil {
				t.Error(e)
			}
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("new configuration waited for the superseded download")
		}
	}
	close(release)
	if cancelled != 1 {
		t.Fatalf("superseded candidates: %d", cancelled)
	}
	readers.Wait()
	if err := ruleEcho(live); err != nil {
		t.Fatal(err)
	}
	ruleProbe(t, n, hits, "new.example", true)
	ruleProbe(t, n, hits, "old.example", false)
	// Only a committed generation can seed the offline restart.
	if err := sb.Reload(&first, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	sb.Stop()
	sb.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, ruleRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") }))
	}
	if err := sb.Start(&first, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatalf("offline restart after first live rule-set: %v", err)
	}
	ruleProbe(t, n, hits, "new.example", false)

}
