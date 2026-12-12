package singbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
)

func TestRecheckAliasConsistency(t *testing.T) {
	for _, when := range []string{"before-new", "before-start", "after-start"} {
		t.Run(when, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "local.json")
			write := func(payload string) {
				t.Helper()
				if err := os.WriteFile(path+".next", []byte(payload), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".next", path); err != nil {
					t.Fatal(err)
				}
			}
			valid := warmBody("old.example")
			conflict := "{\"version\":3,\"rules\":[{\"ip_cidr\":\"192.0.2.1/32\"}]}"
			if when == "before-new" {
				write(conflict)
			} else {
				write(valid)
			}
			local := func(tag string) M { return M{"type": "local", "tag": tag, "format": "source", "path": path} }
			cfg := M{"dns": M{"servers": []M{{"type": "hosts", "tag": "base", "predefined": M{"old.example": "192.0.2.1"}}, {"type": "hosts", "tag": "hit", "predefined": M{"old.example": "192.0.2.2"}}}, "rules": []M{{"rule_set": "dns-only", "query_type": "A", "action": "route", "server": "hit"}}},
				"route": M{"default_domain_resolver": "base", "rule_set": []M{local("block"), local("dns-only")}, "rules": []M{{"rule_set": "block", "action": "reject"}}}, "log": M{"level": "error"}}
			ctx := include.Context(context.Background())
			opts, err := parseOptions(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			b, err := box.New(box.Options{Context: ctx, Options: opts})
			if err != nil {
				if when == "before-new" {
					t.Log("invalid configuration rejected", err)
					return
				}
				t.Fatal(err)
			}
			defer b.Close()
			if when == "before-start" {
				write(conflict)
			}
			err = b.Start()
			if err != nil {
				if when != "after-start" {
					t.Log("rejected before startup", err)
					return
				}
				t.Fatal(err)
			}
			if when == "before-new" {
				t.Fatal("expected invalid initial configuration to fail")
			}
			r, _ := b.Router().RuleSet("block")
			d, _ := b.Router().RuleSet("dns-only")
			matches := func(s adapter.RuleSet) bool { return s.Match(&adapter.InboundContext{Domain: "old.example"}) }
			if when == "after-start" {
				if !matches(r) || !matches(d) {
					t.Fatal("initial mismatch")
				}
				write(conflict)
			}
			time.Sleep(1400 * time.Millisecond)
			result := fmt.Sprintf("when=%s same path: route.ip=%t dns.ip=%t route.old=%t dns.old=%t", when, r.Metadata().ContainsIPCIDRRule, d.Metadata().ContainsIPCIDRRule, matches(r), matches(d))
			t.Log(result)
			if r.Metadata().ContainsIPCIDRRule || d.Metadata().ContainsIPCIDRRule || !matches(r) || !matches(d) {
				t.Error("same source split after DNS metadata rejection")
			}
			write(warmBody("new.example"))
			deadline := time.Now().Add(3 * time.Second)
			for !r.Match(&adapter.InboundContext{Domain: "new.example"}) || !d.Match(&adapter.InboundContext{Domain: "new.example"}) {
				if time.Now().After(deadline) {
					t.Fatal("aliases failed to recover")
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Logf("recovered: route.new=%t dns.new=%t", r.Match(&adapter.InboundContext{Domain: "new.example"}), d.Match(&adapter.InboundContext{Domain: "new.example"}))
		})
	}
}
