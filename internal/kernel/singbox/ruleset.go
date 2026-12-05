package singbox

import (
	"context"
	"fmt"
	"golang.org/x/sync/errgroup"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/experimental/cachefile"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/service"

	"github.com/cedar2025/xboard-node/internal/model"
)

// Include all aliases of an overridden panel set: sing-box starts every tag
// in the definition, even if only one alias is referenced by a panel rule.
func panelRemoteTags(node *model.NodeSpec, opts option.Options) map[string]string {
	tags := make(map[string]string)
	for _, route := range node.Routes {
		for _, item := range route.Match {
			if tag, url, _, ok := parseGeoRuleSet(item); ok {
				tags[tag] = url
			}
		}
	}
	if opts.Route != nil {
		for _, set := range opts.Route.RuleSet {
			for _, tag := range set.Tag {
				if _, ok := tags[tag]; ok {
					for _, alias := range set.Tag {
						if _, exists := tags[alias]; !exists {
							tags[alias] = ""
						}
					}
					break
				}
			}
		}
	}
	return tags
}

func (s *SingBox) downloadPolicy(node *model.NodeSpec, opts option.Options) *rule.RemoteDownloadPolicy {
	tags := panelRemoteTags(node, opts)
	if !hasRemoteSets(opts) {
		return nil
	}
	return &rule.RemoteDownloadPolicy{Ready: make(chan struct{}), Context: s.resourceCtx, Client: func(tag, url string, transport http.RoundTripper) (*http.Client, int64) {
		source, managed := tags[tag]
		const maxBytes = 256 << 20
		if (managed && url == source) || strings.HasPrefix(strings.ToLower(url), "https:") {
			return s.publicClient(s.ruleSetTimeout, transport), maxBytes
		}
		// Explicit local HTTP mirrors retain their configured transport.
		return &http.Client{Timeout: s.ruleSetTimeout, Transport: transport}, maxBytes
	}}
}

func (s *SingBox) prepareRemoteSets(parent context.Context, opts option.Options, policy *rule.RemoteDownloadPolicy) error {
	if policy == nil || opts.Route == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, s.ruleSetTimeout)
	defer cancel()
	oldEnv, newEnv := resourceEnvironment(s.activeOptions), resourceEnvironment(opts)
	if !reflect.DeepEqual(oldEnv, newEnv) {
		// PreStart initializes transports and DNS with the candidate rule sets.
		// It neither binds the production listener nor opens its cache file.
		newEnv.Route = opts.Route
		probeCtx := service.ContextWith(include.Context(ctx), policy)
		sandbox, err := box.New(box.Options{Context: probeCtx, Options: newEnv})
		if err != nil {
			return fmt.Errorf("candidate download environment: %w", err)
		}
		defer sandbox.Close()
		return policy.CaptureWithCache(s.routingCache(opts), sandbox.PreStart)
	}
	// A cached candidate may legitimately change the metadata used by the
	// candidate DNS rules. Validate those rules together at publication.
	probeCtx := service.ContextWith[adapter.DNSRuleSetUpdateValidator](service.ExtendContext(s.ctx), nil)
	probeCtx = service.ContextWith[adapter.CacheFile](probeCtx, s.routingCache(opts))
	start := adapter.NewHTTPStartContext()
	defer start.Close()
	group, runCtx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for _, set := range opts.Route.RuleSet {
		if set.Type != C.RuleSetTypeRemote {
			continue
		}
		for _, tag := range set.Tag {
			group.Go(func() error {
				if err := runCtx.Err(); err != nil {
					return err
				}
				probe, err := rule.NewRemoteRuleSet(probeCtx, log.NewNOPFactory().Logger(), tag, set)
				if err != nil {
					return err
				}
				if err := policy.Prepare(runCtx, probe, start); err != nil {
					return fmt.Errorf("prepare rule-set %s: %w", tag, err)
				}
				return nil
			})
		}
	}
	return group.Wait()
}

func hasRemoteSets(opts option.Options) bool {
	if opts.Route != nil {
		for _, set := range opts.Route.RuleSet {
			if set.Type == C.RuleSetTypeRemote {
				return true
			}
		}
	}
	return false
}

// A pre-started download environment has candidate outbounds and resolvers but
// no inbound sockets, control APIs or on-disk cache competing with the live box.
func resourceEnvironment(opts option.Options) option.Options {
	env := option.Options{Outbounds: opts.Outbounds, Endpoints: opts.Endpoints, DNS: opts.DNS, HTTPClients: opts.HTTPClients, Certificate: opts.Certificate, CertificateProviders: opts.CertificateProviders}
	if opts.Route != nil {
		route := *opts.Route
		route.Rules = nil
		route.RuleSet = nil
		env.Route = &route
	}
	return env
}

func (s *SingBox) routingCache(opts option.Options) adapter.CacheFile {
	if opts.Experimental == nil || opts.Experimental.CacheFile == nil || !opts.Experimental.CacheFile.Enabled {
		return nil
	}
	if s.lazyCache != nil {
		return s.lazyCache
	}
	return service.FromContext[adapter.CacheFile](s.ctx)
}

func (s *SingBox) openRoutingCache(opts option.Options) error {
	if !hasRemoteSets(opts) || opts.Experimental == nil || opts.Experimental.CacheFile == nil || !opts.Experimental.CacheFile.Enabled || s.routingCache(opts) != nil {
		return nil
	}
	settings := *opts.Experimental.CacheFile
	if err := os.MkdirAll(filepath.Dir(settings.Path), 0755); err != nil {
		return err
	}
	logger := log.NewNOPFactory().Logger()
	scope := adapter.NewScope(s.ctx, logger)
	cache := cachefile.New(scope.Context(), logger, settings)
	if err := cache.Start(adapter.StartStateInitialize, scope); err != nil {
		scope.Close()
		return err
	}
	s.lazyCache, s.cacheScope = cache, scope
	return nil
}
