package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/download"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-box/option"
)

// This transport deliberately returns a clean EOF when a response body
// is canceled. No socket timing is needed to reproduce the read boundary.
type ruleResponseTransport func(*http.Request) *http.Response

func (f ruleResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

type canceledRuleBody struct {
	ctx     context.Context
	entered chan struct{}
}

func (b *canceledRuleBody) Read([]byte) (int, error) {
	close(b.entered)
	<-b.ctx.Done()
	return 0, io.EOF
}
func (*canceledRuleBody) Close() error { return nil }

func TestRuleDownloadReadBoundary(t *testing.T) {
	old := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"old.example"}})
	next := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"new.example"}})
	dir := t.TempDir()
	file := filepath.Join(dir, "custom.json")
	const tag = "geosite-site"
	write := func(path string) {
		t.Helper()
		data, err := json.Marshal(M{"route": M{"rule_set": []M{{"type": "remote", "tag": tag, "format": "binary", "url": "https://mirror.example/" + path, "update_interval": "24h"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"geosite:site"}, Action: "block"}}}
	hits := ruleEchoProxy(t, n)
	s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: file, LogLevel: "error"})
	entered := make(chan struct{})
	timeoutEntered := make(chan struct{})
	s.publicClient = func(timeout time.Duration, _ http.RoundTripper) *http.Client {
		return download.Client(timeout, ruleResponseTransport(func(req *http.Request) *http.Response {
			var body io.ReadCloser
			switch req.URL.Path {
			case "/initial":
				body = io.NopCloser(bytes.NewReader(old))
			case "/cancel":
				body = &canceledRuleBody{req.Context(), entered}
			case "/timeout":
				body = &canceledRuleBody{req.Context(), timeoutEntered}
			case "/empty":
				body = http.NoBody
			case "/invalid":
				body = io.NopCloser(strings.NewReader("not an SRS"))
			case "/valid":
				body = io.NopCloser(bytes.NewReader(next))
			default:
				panic("unexpected test URL")
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {req.URL.Path}}, Request: req, ContentLength: -1, Body: body}
		}))
	}
	write("initial")
	if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	before := s.box
	cache := s.routingCache(s.activeOptions)
	if cache == nil {
		t.Fatal("missing disk cache")
	}
	original := cache.LoadRuleSet(tag)
	if original == nil || original.LastEtag != "/initial" || !bytes.Equal(original.Content, old) {
		t.Fatal("initial cache not committed")
	}
	for _, tc := range []string{"cancel", "empty", "timeout", "invalid", "valid"} {
		write(tc)
		ctx, cancel := context.WithCancel(context.Background())
		s.SetResourceContext(ctx)
		s.ruleSetTimeout = 3 * time.Second
		if tc == "timeout" {
			s.ruleSetTimeout = 200 * time.Millisecond
		}
		done := make(chan error, 1)
		go func() { done <- s.Reload(n, testUsers, kernel.TLSCert{}) }()
		if tc == "cancel" {
			select {
			case <-entered:
				cancel()
			case <-time.After(4 * time.Second):
				cancel()
				t.Fatal("body read never started")
			}
		}
		var err error
		select {
		case err = <-done:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("reload did not return")
		}
		cancel()
		t.Logf("%s result: %v", tc, err)
		if tc == "valid" {
			if err != nil {
				t.Fatal(err)
			}
			saved := cache.LoadRuleSet(tag)
			if saved == nil || saved.LastEtag != "/valid" || !bytes.Equal(saved.Content, next) {
				t.Fatal("valid response not committed")
			}
			ruleProbe(t, n, hits, "old.example", true)
			ruleProbe(t, n, hits, "new.example", false)
			continue
		}
		if !errors.Is(err, kernel.ErrResourcePreparation) {
			t.Fatalf("%s missing preparation error: %v", tc, err)
		}
		switch tc {
		case "cancel":
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case "timeout":
			select {
			case <-timeoutEntered:
			default:
				t.Fatal("deadline before body read")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
		default:
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if tc == "empty" && !errors.Is(err, io.EOF) {
				t.Fatalf("expected real EOF: %v", err)
			}
		}
		if s.box != before || !reflect.DeepEqual(original, cache.LoadRuleSet(tag)) {
			t.Fatalf("%s changed active generation or cache", tc)
		}
		ruleProbe(t, n, hits, "old.example", false)
		ruleProbe(t, n, hits, "new.example", true)
	}
}
