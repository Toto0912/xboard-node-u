package singbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
	boxlog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	nativeRoute "github.com/sagernet/sing-box/route"
	"github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common/auth"
	singJSON "github.com/sagernet/sing/common/json"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"golang.org/x/time/rate"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/download"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

// SingBox implements kernel.Kernel by embedding sing-box as a Go library.
//
// Supported protocols use the compatibility patch's UpdatableInbound interface
// to change credentials without restarting listeners. Other protocols rebuild
// the instance with rollback on failure.
type SingBox struct {
	cfg            config.KernelConfig
	activeOptions  option.Options
	lazyCache      adapter.CacheFile
	cacheScope     *adapter.Scope
	resourceCtx    context.Context
	ruleSetTimeout time.Duration
	publicClient   func(time.Duration, http.RoundTripper) *http.Client

	candidateMu       sync.Mutex
	cancelPreparation context.CancelFunc
	running           atomic.Bool
	statusTracker     atomic.Pointer[ConnTracker]
	mu                sync.RWMutex
	box               *box.Box
	ctx               context.Context
	cancel            context.CancelFunc

	users      []model.UserSpec
	nodeConfig *model.NodeSpec
	tls        kernel.TLSCert

	// connTracker is our lightweight in-process byte/IP tracker.
	// Created fresh on every Start (full restart).
	// Survives Reload (hot-swap) since live connections persist.
	connTracker *ConnTracker
	sessions    *kernel.SessionDrain

	// speedLimitFunc resolves a user UUID to a *rate.Limiter.
	// Set once by SetSpeedLimitFunc and forwarded to every new ConnTracker.
	speedLimitFunc func(string) *rate.Limiter

	// deviceLimitFunc resolves a user UUID to (limit, hasLimit) for gate-keeping.
	// Set once by SetDeviceLimitFunc and forwarded to every new ConnTracker.
	deviceLimitFunc func(string) (int, bool)
	userPolicy      *kernel.UserPolicy

	// trackerRegistered prevents duplicate AppendTracker calls on the same
	// Router instance during Reload. Reset to false on full restart.
	trackerRegistered bool
}

func New(cfg config.KernelConfig) *SingBox {
	return &SingBox{cfg: cfg, resourceCtx: context.Background(), ruleSetTimeout: 30 * time.Second, publicClient: download.Client}
}

var _ kernel.Kernel = (*SingBox)(nil)

func (s *SingBox) SetResourceContext(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceCtx = ctx
}

func (s *SingBox) Name() string { return "sing-box" }

func (s *SingBox) Capabilities() kernel.Capabilities {
	return kernel.Capabilities{
		PerUserSpeedLimit:    true,
		DeviceLimit:          true,
		BuiltInTrafficStats:  false,
		AliveIPTracking:      true,
		ForceCloseConnection: false,
		ForceCloseUser:       true,
	}
}

func (s *SingBox) Protocols() []string {
	return []string{
		"vmess", "vless", "trojan", "shadowsocks",
		"hysteria", "hysteria2", "tuic", "naive", "socks", "http", "anytls", "mieru",
	}
}

func (s *SingBox) nextCandidate() (context.Context, context.CancelFunc) {
	s.candidateMu.Lock()
	defer s.candidateMu.Unlock()
	if s.cancelPreparation != nil {
		s.cancelPreparation()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelPreparation = cancel
	return ctx, cancel
}

func (s *SingBox) Start(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	ctx, cancel := s.nextCandidate()
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if s.box != nil {
		return s.reloadCandidate(ctx, nodeConfig, users, tls)
	}

	opts, err := s.effectiveOptions(include.Context(context.Background()), nodeConfig, users, tls)
	if err != nil {
		return err
	}
	return s.startOptions(ctx, nodeConfig, users, tls, opts, s.downloadPolicy(nodeConfig, opts))
}

func parseOptions(ctx context.Context, cfg M) (option.Options, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return option.Options{}, err
	}
	opts, err := singJSON.UnmarshalExtendedContext[option.Options](ctx, data)
	if err != nil {
		return option.Options{}, fmt.Errorf("parse sing-box options: %w", err)
	}
	return opts, nil
}

func (s *SingBox) startOptions(startup context.Context, nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert, opts option.Options, policy *rule.RemoteDownloadPolicy) error {
	if opts.Experimental != nil && opts.Experimental.CacheFile != nil && opts.Experimental.CacheFile.Enabled && opts.Experimental.CacheFile.Path != "" {
		if err := os.MkdirAll(filepath.Dir(opts.Experimental.CacheFile.Path), 0755); err != nil {
			return fmt.Errorf("create cache_file directory: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopStartup := context.AfterFunc(startup, cancel)
	defer stopStartup()
	ctx = include.Context(ctx)
	ctx = service.ContextWith(ctx, policy)

	instance, err := box.New(box.Options{
		Context: ctx,
		Options: opts,
	})
	if err != nil {
		cancel()
		return fmt.Errorf("create sing-box instance: %w", err)
	}

	// Preserve cumulative counters across configuration reloads.
	if s.connTracker == nil {
		s.connTracker = NewConnTracker(0)
		s.statusTracker.Store(s.connTracker)
	}
	s.connTracker.userPolicy.Store(s.userPolicy)
	setTrackerUsers(s.connTracker, nodeConfig.Protocol, users)
	if s.speedLimitFunc != nil {
		s.connTracker.SetSpeedLimitFunc(s.speedLimitFunc)
	}
	if s.deviceLimitFunc != nil {
		s.connTracker.SetDeviceLimitFunc(s.deviceLimitFunc)
	}

	s.trackerRegistered = false
	s.registerTracker(ctx)
	// Register accounting before any listener can accept traffic.
	if err := instance.Start(); err != nil {
		instance.Close()
		cancel()
		return fmt.Errorf("start sing-box: %w", err)
	}
	if !stopStartup() || startup.Err() != nil {
		cancel()
		instance.Close()
		return startup.Err()
	}
	policy.Commit(service.FromContext[adapter.CacheFile](ctx), boxlog.NewNOPFactory().Logger())
	s.activeOptions = opts
	s.box = instance
	s.running.Store(true)
	s.ctx = ctx
	s.cancel = cancel
	s.users = users
	s.nodeConfig = nodeConfig
	s.tls = tls

	nlog.Core().Debug("sing-box started", "users", len(users))
	return nil
}

// Reload rebuilds the box when node configuration changes. User-only changes
// use UpdateUsers and keep existing connections and listeners alive.
func (s *SingBox) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	ctx, cancel := s.nextCandidate()
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reloadCandidate(ctx, nodeConfig, users, tls)
}

func (s *SingBox) reloadLocked(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	return s.reloadCandidate(s.resourceCtx, nodeConfig, users, tls)
}

func (s *SingBox) reloadCandidate(ctx context.Context, nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	if s.box == nil {
		return fmt.Errorf("not running")
	}
	// Validate before releasing the current listeners.
	opts, err := s.effectiveOptions(s.ctx, nodeConfig, users, tls)
	if err != nil {
		return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
	}
	policy := s.downloadPolicy(nodeConfig, opts)
	added, removed := kernel.UserDiff(s.users, users)
	hot := len(added) == 0 && len(removed) == 0 && routeOnly(s.activeOptions, opts, s.cfg.ConfigDir) && reflect.DeepEqual(s.tls, tls)
	if err := s.openRoutingCache(opts); err != nil {
		return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.resourceCtx, cancel)
	defer stop()
	router := s.box.Router().(*nativeRoute.Router)
	oldUpdater := router.CurrentRuleSetUpdater()
	if oldUpdater != nil && policy != nil {
		stopObserving := oldUpdater.ObserveRefreshes(policy)
		defer stopObserving()
	}
	if err := s.prepareRemoteSets(ctx, opts, policy); err != nil {
		return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
	}
	var validateFinalRules bool
	if oldUpdater != nil && policy != nil {
		oldUpdater.Pause()
		defer oldUpdater.Start()
		validateFinalRules, err = policy.ReconcilePrepared(s.routingCache(opts))
		if err != nil {
			return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
		}
	}
	if hot {
		if err := router.ReplaceRouting(ctx, *opts.Route, policy, s.routingCache(opts)); err == nil {
			s.activeOptions = opts
			s.users = users
			s.nodeConfig = nodeConfig
			s.tls = tls
			nlog.Core().Info("sing-box: routing updated in place")
			return nil
		} else if !errors.Is(err, nativeRoute.ErrRouteRuntimeChange) {
			return fmt.Errorf("%w: %w", kernel.ErrResourcePreparation, err)
		}
	}
	if validateFinalRules {
		// Revalidate the new contents against the full candidate DNS and route
		// configuration before giving up the live listeners.
		env := resourceEnvironment(opts)
		env.Route = opts.Route
		probe, err := box.New(box.Options{Context: service.ContextWith(include.Context(ctx), policy), Options: env})
		if err == nil {
			err = probe.PreStart()
			if err == nil {
				err = probe.Router().(*nativeRoute.Router).ValidateRuleActions()
			}
			probe.Close()
		}
		if err != nil {
			return fmt.Errorf("%w: validate refreshed rules: %w", kernel.ErrResourcePreparation, err)
		}
	}
	nlog.Core().Info("sing-box: full reload for listener, accounts, DNS, outbound or platform configuration change")
	previous := s.activeOptions
	oldNode, oldUsers, oldTLS := s.nodeConfig, s.users, s.tls
	rollbackPolicy := s.downloadPolicy(oldNode, previous)
	if rollbackPolicy != nil && oldUpdater != nil {
		// The candidate may remove every remote rule, including the last one.
		oldUpdater.Pause()
		oldUpdater.CopyConfirmedTo(rollbackPolicy)
	}
	s.stop()
	if err := s.startOptions(ctx, nodeConfig, users, tls, opts, policy); err != nil {
		allowed := model.IntersectUsers(oldUsers, users)
		if len(allowed) == 0 {
			return err
		}
		// Rebuild only account records. Routing, resolvers, outbounds and
		// certificates belong to the last applied snapshot, not today's file.
		accounts, rollbackErr := parseOptions(include.Context(context.Background()), M{"inbounds": []M{buildInbound(oldNode, allowed, oldTLS)}})
		if rollbackErr == nil {
			previous.Inbounds = accounts.Inbounds
			rollbackErr = s.startOptions(s.resourceCtx, oldNode, allowed, oldTLS, previous, rollbackPolicy)
		}
		if rollbackErr != nil {
			return fmt.Errorf("reload: %v; restore previous config: %w", err, rollbackErr)
		}
		return &kernel.RestoredError{Cause: err, Users: allowed}
	}
	return nil
}

// registerTracker wires the ConnTracker to the current Router exactly once.
// The ConnTracker handles both byte counting and optional rate limiting
// in a single wrapper, so no additional trackers are needed.
func (s *SingBox) registerTracker(ctx context.Context) {
	if s.trackerRegistered {
		return
	}
	router := service.FromContext[adapter.Router](ctx)
	if router == nil {
		return
	}
	if s.connTracker != nil {
		s.sessions = new(kernel.SessionDrain)
		router.AppendTracker(&scopedTracker{s.connTracker, s.sessions})
	}
	s.trackerRegistered = true
}

type scopedTracker struct {
	*ConnTracker
	sessions *kernel.SessionDrain
}

func (t *scopedTracker) TrackSession(conn io.Closer, onClose N.CloseHandlerFunc) (N.CloseHandlerFunc, bool) {
	finish, ok := t.sessions.Begin(func() { _ = conn.Close() })
	if !ok {
		return nil, false
	}
	return N.OnceClose(func(err error) {
		defer finish()
		if onClose != nil {
			onClose(err)
		}
	}), true
}

func (s *SingBox) Stop() {
	_, cancel := s.nextCandidate()
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop()
}

func (s *SingBox) stop() {
	if s.box == nil {
		return
	}

	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if !s.sessions.CloseAndWait() {
		nlog.Core().Warn("sing-box: session drain timed out; reporting available counters")
	}
	s.box.Close()
	if s.cacheScope != nil {
		s.cacheScope.Close()
		s.cacheScope = nil
		s.lazyCache = nil
	}
	s.running.Store(false)
	s.box = nil
	s.ctx = nil
}

func (s *SingBox) IsRunning() bool {
	return s.running.Load()
}

// connTrackerLocked returns the connTracker under a read-optimised lock.
func (s *SingBox) connTrackerSafe() *ConnTracker {
	return s.statusTracker.Load()
}

// SetSpeedLimitFunc configures per-user bandwidth throttling.
func (s *SingBox) SetSpeedLimitFunc(fn func(uuid string) *rate.Limiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speedLimitFunc = fn
	if s.connTracker != nil {
		s.connTracker.SetSpeedLimitFunc(fn)
	}
}

func (s *SingBox) SetUserPolicy(p *kernel.UserPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userPolicy = p
	if s.connTracker != nil {
		s.connTracker.userPolicy.Store(p)
	}
}

// SetDeviceLimitFunc configures per-user device limit gate-keeping.
// Connections exceeding the limit are rejected at connect time.
func (s *SingBox) SetDeviceLimitFunc(fn func(uuid string) (int, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deviceLimitFunc = fn
	if s.connTracker != nil {
		s.connTracker.SetDeviceLimitFunc(fn)
	}
}

// UpdateGlobalDevices updates the global device state from panel (for multi-node).
func (s *SingBox) UpdateGlobalDevices(users map[int][]string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.connTracker != nil {
		s.connTracker.UpdateGlobalDevices(users)
	}
}

// ClearGlobalDevices clears the global device state (on WS disconnect).
func (s *SingBox) ClearGlobalDevices() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.connTracker != nil {
		s.connTracker.ClearGlobalDevices()
	}
}

// ─── User management (non-disruptive) ───────────────────────────────────────

// AddUsers hot-swaps users into running inbounds. Zero connection disruption.
func (s *SingBox) AddUsers(users []model.UserSpec) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.box == nil {
		return 0, fmt.Errorf("not running")
	}

	existing := make(map[int]struct{}, len(s.users))
	for _, u := range s.users {
		existing[u.ID] = struct{}{}
	}
	var toAdd []model.UserSpec
	for _, u := range users {
		if _, dup := existing[u.ID]; !dup {
			toAdd = append(toAdd, u)
		}
	}
	if len(toAdd) == 0 {
		return 0, nil
	}

	merged := append(append([]model.UserSpec{}, s.users...), toAdd...)
	if err := s.reloadInboundsLocked(merged); err != nil {
		return 0, err
	}
	s.users = merged
	return len(toAdd), nil
}

// RemoveUsers hot-swaps users out of running inbounds. Zero connection disruption
// for remaining users.
func (s *SingBox) RemoveUsers(users []model.UserSpec) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.box == nil {
		return 0, fmt.Errorf("not running")
	}

	removeSet := make(map[int]struct{}, len(users))
	for _, u := range users {
		removeSet[u.ID] = struct{}{}
	}
	var kept []model.UserSpec
	removed := 0
	for _, u := range s.users {
		if _, rm := removeSet[u.ID]; rm {
			removed++
		} else {
			kept = append(kept, u)
		}
	}
	if removed == 0 {
		return 0, nil
	}

	if err := s.reloadInboundsLocked(kept); err != nil {
		return 0, err
	}
	s.users = kept
	return removed, nil
}

// UpdateUsers replaces the entire user set atomically via hot-swap.
func (s *SingBox) UpdateUsers(users []model.UserSpec) (added, removed int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.box == nil {
		return 0, 0, fmt.Errorf("not running")
	}

	toAdd, toRemove := kernel.UserDiff(s.users, users)
	added, removed = len(toAdd), len(toRemove)

	if added == 0 && removed == 0 {
		// Only limits may have changed — update tracker map.
		if s.connTracker != nil {
			setTrackerUsers(s.connTracker, s.nodeConfig.Protocol, users)
		}
		s.users = users
		return 0, 0, nil
	}

	if err = s.reloadInboundsLocked(users); err != nil {
		return 0, 0, err
	}
	s.users = users
	return
}

// Decode only the account records produced by the same inbound builder as a cold start.
func updateEncodedUsers[T any](data []byte, update func([]T) error) error {
	var users []T
	if err := json.Unmarshal(data, &users); err != nil {
		return err
	}
	if len(users) == 0 {
		// The kernel's full configuration decoder represents an empty list as nil.
		users = nil
	}
	return update(users)
}

// reloadInboundsLocked hot-swaps inbound users using UpdatableInbound.
// Must be called with s.mu held.
func (s *SingBox) reloadInboundsLocked(users []model.UserSpec) error {
	inbound := buildInbound(s.nodeConfig, users, s.tls)
	if inbound == nil {
		return s.reloadLocked(s.nodeConfig, users, s.tls)
	}
	im := service.FromContext[adapter.InboundManager](s.ctx)
	if im == nil {
		return fmt.Errorf("inbound manager not available")
	}
	tag, _ := inbound["tag"].(string)
	existing, ok := im.Get(tag)
	if !ok || existing.Type() != inbound["type"] {
		return s.reloadLocked(s.nodeConfig, users, s.tls)
	}
	accounts, err := parseOptions(s.ctx, M{"inbounds": []M{inbound}})
	if err != nil {
		return err
	}
	data, err := json.Marshal(inbound["users"])
	if err != nil {
		return fmt.Errorf("marshal inbound users: %w", err)
	}
	switch v := existing.(type) {
	case adapter.UpdatableInbound[option.VMessUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[option.VLESSUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[option.TrojanUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[option.Hysteria2User]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableShadowsocksInbound:
		err = updateEncodedUsers(data, v.UpdateUsersByOptions)
	case adapter.UpdatableInbound[option.TUICUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[option.AnyTLSUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[option.MieruUser]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	case adapter.UpdatableInbound[auth.User]:
		err = updateEncodedUsers(data, v.UpdateUsers)
	default:
		err = fmt.Errorf("live user update unsupported")
	}
	if err != nil {
		nlog.Core().Warn("incremental update unavailable, rebuilding kernel", "tag", tag, "error", err)
		return s.reloadLocked(s.nodeConfig, users, s.tls)
	}

	if s.connTracker != nil {
		setTrackerUsers(s.connTracker, s.nodeConfig.Protocol, users)
	}

	s.activeOptions.Inbounds = accounts.Inbounds
	nlog.Core().Debug("sing-box users hot-swapped", "users", len(users))
	return nil
}

// ─── Observability ──────────────────────────────────────────────────────────
func (s *SingBox) GetUserTraffic(_ context.Context) (traffic map[int][2]int64, aliveIPs map[int]map[string]bool, connCount int, err error) {
	ct := s.connTrackerSafe()
	if ct == nil {
		return nil, nil, 0, nil
	}
	traffic, aliveIPs, connCount = ct.GetUserTraffic()
	return traffic, aliveIPs, connCount, nil
}

// CloseConnection force-closes a specific connection by its ID.
func (s *SingBox) CloseConnection(_ context.Context, connID string) error {
	ct := s.connTrackerSafe()
	if ct == nil {
		return fmt.Errorf("not running")
	}
	if !ct.CloseByID(connID) {
		nlog.Core().Debug("CloseConnection: connection not found (already closed?)", "id", connID)
	}
	return nil
}

// CloseUserConnections terminates all connections for a user UUID.
func (s *SingBox) CloseUserConnections(_ context.Context, uuid string) error {
	ct := s.connTrackerSafe()
	if ct == nil {
		return nil
	}
	ct.CloseByUUID(uuid)
	return nil
}

// Naive exposes the numeric login to the router. Limits are keyed by UUID for every protocol.
func setTrackerUsers(t *ConnTracker, protocol string, users []model.UserSpec) {
	ids := make(map[string]int, len(users))
	var names map[string]string
	if protocol == "naive" {
		names = make(map[string]string, len(users))
	}
	for _, u := range users {
		ids[u.UUID] = u.ID
		if names != nil {
			names[strconv.Itoa(u.ID)] = u.UUID
		}
	}
	if protocol == "hysteria2" {
		protocol = "hysteria"
	}
	t.setUserMaps(ids, names, protocol+"-in")
}

func routeOnly(old, next option.Options, dir string) bool {
	if old.Route == nil || next.Route == nil || !reflect.DeepEqual(old.Inbounds, next.Inbounds) {
		return false
	}
	// Compare the effective JSON, including TLS credentials and custom settings.
	var left, right M
	if json.Unmarshal(old.RawMessage, &left) != nil || json.Unmarshal(next.RawMessage, &right) != nil {
		return false
	}
	// A cache used solely by remote rule sets can be opened on demand.
	expected := M{"cache_file": M{"enabled": true, "path": filepath.Join(dir, "cache.db")}}
	for _, config := range []M{left, right} {
		// Typed inbounds above include successful live account updates and rollback.
		delete(config, "inbounds")
		if hasRemoteSets(old) != hasRemoteSets(next) && dir != "" && reflect.DeepEqual(config["experimental"], expected) {
			delete(config, "experimental")
		}

		r, ok := config["route"].(M)
		if !ok {
			return false
		}
		delete(r, "rules")
		delete(r, "rule_set")
	}
	return reflect.DeepEqual(left, right)
}
