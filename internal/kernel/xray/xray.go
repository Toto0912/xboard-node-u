package xray

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	inboundWorker "github.com/xtls/xray-core/app/proxyman/inbound"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/uuid"
	xrayCore "github.com/xtls/xray-core/core"
	featurebandwidth "github.com/xtls/xray-core/features/bandwidth"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/infra/conf/serial"
	xrayProxy "github.com/xtls/xray-core/proxy"
	hysteriaAccount "github.com/xtls/xray-core/proxy/hysteria/account"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	ss2022 "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/proxy/trojan"
	"github.com/xtls/xray-core/proxy/vless"
	"github.com/xtls/xray-core/proxy/vmess"
	"golang.org/x/time/rate"

	_ "github.com/xtls/xray-core/main/distro/all"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/kernel/geodata"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

const (
	// startTimeout caps how long instance.Start() may block.
	startTimeout = 30 * time.Second
)

// Xray implements kernel.Kernel by embedding xray-core as a Go library.
//
// Lifecycle:  Start  →  running  →  Stop / Reload
//
// Lock discipline:
//   - mu is held only for brief field swaps (microseconds).
//   - instance.Start() and instance.Close() run OUTSIDE the lock.
//   - running (atomic) gates fast-path checks in IsRunning / GetConnections.
type Xray struct {
	resourceCtx context.Context
	cfg         config.KernelConfig
	lifecycleMu sync.Mutex
	// A partial native update requires a full roster before another grant.
	nativeUsersDirty bool // protected by lifecycleMu

	// mu protects instance, limitDispatcher, users, protocol, inboundTag,
	// lastKernelHash, and cumTraffic. Never held during slow I/O.
	mu              sync.Mutex
	sessions        *kernel.SessionDrain
	instance        *xrayCore.Instance
	limitDispatcher *LimitDispatcher
	users           []model.UserSpec
	nodeConfig      *model.NodeSpec
	tls             kernel.TLSCert
	protocol        string
	inboundTag      string
	lastKernelHash  string
	cumTraffic      map[int][2]int64
	speedLimitFunc  func(string) *rate.Limiter
	userPolicy      atomic.Pointer[kernel.UserPolicy]
	bandwidthEmails map[string]struct{}

	// running is set after a successful Start and cleared before shutdown.
	// Atomic so IsRunning / GetConnections never block.
	running atomic.Bool
}

func New(cfg config.KernelConfig) *Xray {
	return &Xray{
		cfg:         cfg,
		resourceCtx: context.Background(),
		cumTraffic:  make(map[int][2]int64),
	}
}

// ValidateRoster checks native account syntax before changing a live listener.
func (x *Xray) ValidateRoster(n *model.NodeSpec, users []model.UserSpec) error {
	for _, u := range users {
		if u.UUID == "" {
			return fmt.Errorf("empty credential for user %d", u.ID)
		}
		if n.Protocol == "vmess" || n.Protocol == "vless" {
			if _, err := uuid.ParseString(u.UUID); err != nil {
				return fmt.Errorf("invalid %s credential for user %d", strings.ToUpper(n.Protocol), u.ID)
			}
		}
	}
	return nil
}

func (x *Xray) Name() string { return "xray" }

func (x *Xray) Capabilities() kernel.Capabilities {
	return kernel.Capabilities{
		PerUserSpeedLimit:    true,
		DeviceLimit:          true,
		BuiltInTrafficStats:  true,
		AliveIPTracking:      true,
		ForceCloseConnection: false,
		ForceCloseUser:       false,
	}
}

func (x *Xray) Protocols() []string {
	return []string{
		"vmess", "vless", "trojan", "shadowsocks",
		"hysteria",
	}
}

// ─── Lifecycle ──────────────────────────────────────────────────────────────

// Start validates and creates the replacement before releasing existing listeners.
// Restarting a configured instance may interrupt connections. Startup failure
// attempts to restore the previous configuration. Lifecycle operations are serialized.
func (x *Xray) Start(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	return x.startLocked(nodeConfig, users, tls)
}

func (x *Xray) startLocked(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	// ── Phase 1: Build config (no shared state) ─────────────────────────
	prepareError := func(err error) error {
		if x.IsRunning() {
			return errors.Join(kernel.ErrResourcePreparation, err)
		}
		return err
	}
	if err := x.ValidateRoster(nodeConfig, users); err != nil {
		return prepareError(err)
	}
	pbConfig, err := parseConfig(x.resourceCtx, x.cfg, nodeConfig, users, tls, false)
	if err != nil {
		return prepareError(err)
	}

	// ── Phase 2: Create instance (global lock for LD capture) ───────────
	xrayCreationMu.Lock()
	sessions := new(kernel.SessionDrain)
	ctx := context.WithValue(context.Background(), inboundWorker.SessionTrackerKey{}, sessions.Begin)
	inst, err := xrayCore.NewWithContext(ctx, pbConfig)
	ld := globalLimitDispatcher.Load()
	xrayCreationMu.Unlock()
	if err != nil {
		return prepareError(fmt.Errorf("create xray: %w", err))
	}

	if ld != nil {
		ld.managedTag = nodeConfig.Protocol + "-in"
		ld.userPolicy = &x.userPolicy
		if slices.Contains([]string{"vless", "vmess", "trojan", "shadowsocks", "hysteria"}, nodeConfig.Protocol) {
			um, err := instanceUserManager(inst, ld.managedTag)
			if err != nil {
				inst.Close()
				return prepareError(fmt.Errorf("read initial inbound accounts: %w", err))
			}
			ld.accounts = make(map[string]protocol.Account, len(users))
			ld.publishAccounts(um.GetUsers(context.Background()))
		}
	}

	// ── Phase 3: Start new (no lock, potentially slow) ──────────────────
	x.mu.Lock()
	old := x.instance
	lookup := x.speedLimitFunc
	previousNode, previousUsers, previousTLS := x.nodeConfig, x.users, x.tls
	x.mu.Unlock()
	x.stopLocked()
	x.installBandwidth(inst, users, lookup)
	if err := startWithTimeout(inst, startTimeout); err != nil {
		inst.Close()
		if old != nil && !x.nativeUsersDirty {
			allowed := model.IntersectUsers(previousUsers, users)
			if len(allowed) == 0 {
				return err
			}
			if restoreErr := x.startLocked(previousNode, allowed, previousTLS); restoreErr != nil {
				return fmt.Errorf("restart failed: %v; restore previous config: %w", err, restoreErr)
			}
			return &kernel.RestoredError{Cause: err, Users: allowed}
		}
		return err
	}

	// ── Phase 4: Swap old → new (brief kernel lock) ─────────────────────
	x.mu.Lock()
	x.instance = inst
	x.sessions = sessions
	x.limitDispatcher = ld
	x.users = slices.Clone(users)
	x.nodeConfig = nodeConfig
	x.tls = tls
	x.protocol = nodeConfig.Protocol
	x.inboundTag = nodeConfig.Protocol + "-in"
	x.lastKernelHash = kernel.ComputeHash(nodeConfig, users)
	x.nativeUsersDirty = false
	x.running.Store(true)
	x.mu.Unlock()

	x.updateDispatcherLimits(users)

	nlog.Core().Info("xray started",
		"users", len(users),
		"protocol", nodeConfig.Protocol,
	)
	return nil
}

// Reload updates dispatcher limits and handles configuration changes.
// Since Xray does not support granular inbound reconstruction without an
// instance restart for most transport/TLS settings, it triggers a full restart
// if any kernel-affecting fields (hash mismatch) have changed.
func (x *Xray) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	if len(users) == 0 {
		x.stopLocked()
		return nil
	}
	newHash := kernel.ComputeHash(nodeConfig, users)

	x.mu.Lock()
	same := x.instance != nil && !x.nativeUsersDirty && x.lastKernelHash == newHash && tlsEqual(x.tls, tls)
	if same {
		x.users = slices.Clone(users)
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		x.updateBandwidthLimits(users)
		nlog.Core().Debug("xray: limits updated, kernel configuration unchanged")
		return nil
	}
	x.mu.Unlock()

	nlog.Core().Info("xray: configuration changed, performing full restart")
	return x.startLocked(nodeConfig, users, tls)
}

// Stop closes the instance synchronously so no listener outlives its service.
func (x *Xray) Stop() {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.stopLocked()
}

func (x *Xray) stopLocked() {
	x.running.Store(false)

	x.mu.Lock()
	inst, sessions := x.instance, x.sessions
	ld := x.limitDispatcher
	x.mu.Unlock()
	if inst == nil {
		return
	}
	if !sessions.CloseAndWait() {
		nlog.Core().Warn("xray: session drain timed out; reporting available counters")
	}
	x.mu.Lock()
	_, _ = x.aggregateStats()
	x.sessions = nil
	x.instance = nil
	x.limitDispatcher = nil
	x.mu.Unlock()

	if inst != nil {
		if err := inst.Close(); err != nil {
			nlog.Core().Warn("xray: close instance", "error", err)
		}
	}
	if ld != nil {
		ld.ResetConns()
	}
}

func (x *Xray) IsRunning() bool { return x.running.Load() }

func tlsEqual(a, b kernel.TLSCert) bool {
	return bytes.Equal(a.CertPEM, b.CertPEM) && bytes.Equal(a.KeyPEM, b.KeyPEM)
}

// ─── Observability ──────────────────────────────────────────────────────────

// GetUserTraffic returns per-user cumulative traffic from xray's built-in
// stats pipeline and connection state from the admission dispatcher when
// available. The dispatcher intentionally no longer wraps transport links,
// so traffic accounting must come from xray-core itself.
func (x *Xray) GetUserTraffic(_ context.Context) (traffic map[int][2]int64, aliveIPs map[int]map[string]bool, connCount int, err error) {
	x.mu.Lock()
	if !x.running.Load() || x.instance == nil {
		traffic = maps.Clone(x.cumTraffic)
		x.mu.Unlock()
		return traffic, nil, 0, nil
	}
	ld := x.limitDispatcher
	traffic, err = x.aggregateStats()
	x.mu.Unlock()
	if err != nil {
		return nil, nil, 0, err
	}

	if ld != nil {
		aliveIPs, connCount = ld.GetConnectionState()
	}
	return traffic, aliveIPs, connCount, nil
}

func (x *Xray) CloseConnection(_ context.Context, _ string) error {
	// No-op: xray doesn't support force-closing individual connections.
	// User removal goes through RemoveUsers which removes the inbound user.
	return nil
}

func (x *Xray) CloseUserConnections(_ context.Context, _ string) error {
	// No-op: handled by RemoveUsers at the xray core level.
	return nil
}

// SetSpeedLimitFunc wires xray's patched bandwidth feature to the shared
// per-user limiter callback used by the service layer. Unlike the old no-op
// behavior, xray now consumes this callback to support dynamic speed updates.
func (x *Xray) SetSpeedLimitFunc(fn func(string) *rate.Limiter) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.mu.Lock()
	x.speedLimitFunc = fn
	x.mu.Unlock()
	x.updateBandwidthLimits(nil)
}

func (x *Xray) SetUserPolicy(p *kernel.UserPolicy) { x.userPolicy.Store(p) }

// SetDeviceLimitFunc is a no-op for xray — device limits are already
// gate-kept by LimitDispatcher.checkDeviceLimit at Dispatch time.
func (x *Xray) SetDeviceLimitFunc(_ func(string) (int, bool)) {}

// UpdateGlobalDevices is a no-op for xray — xray handles device limits differently.
func (x *Xray) UpdateGlobalDevices(_ map[int][]string) {}

// ClearGlobalDevices is a no-op for xray.
func (x *Xray) ClearGlobalDevices() {}

// ─── User management (non-disruptive where possible) ────────────────────────

// AddUsers adds new users to the running kernel via xray's UserManager API.
// For protocols that support UserManager (vmess, vless, trojan, shadowsocks),
// this is truly hitless — no restart, no connection disruption.
// For unsupported protocols (socks, http), falls back to full restart.
//
// Delta "add" events also carry property updates (speed/device limits) for
// existing users, so this method always merges properties and refreshes the
// dispatcher limits — even when no brand-new users need to be added.
func (x *Xray) AddUsers(users []model.UserSpec) (int, error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	if x.nativeUsersDirty {
		return 0, kernel.ErrRosterReconciliation
	}
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}

	merged, _ := model.MergeUserDelta(x.users, users)
	x.mu.Unlock()
	added, _, err := x.updateUsersLocked(merged)
	return added, err
}

// RemoveUsers removes users from the running kernel via xray's UserManager API.
// Truly hitless for supported protocols — remaining connections unaffected.
func (x *Xray) RemoveUsers(users []model.UserSpec) (int, error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	if x.nativeUsersDirty {
		return 0, kernel.ErrRosterReconciliation
	}
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}
	removeSet := make(map[int]struct{}, len(users))
	for _, u := range users {
		removeSet[u.ID] = struct{}{}
	}
	var kept []model.UserSpec
	removed := 0
	for _, u := range x.users {
		if _, rm := removeSet[u.ID]; rm {
			removed++
		} else {
			kept = append(kept, u)
		}
	}
	if removed == 0 {
		x.mu.Unlock()
		return 0, nil
	}

	if len(kept) == 0 {
		x.mu.Unlock()
		x.stopLocked()
		return removed, nil
	}

	um, err := x.getUserManager()
	if err != nil {
		nc, t := x.nodeConfig, x.tls
		x.mu.Unlock()
		nlog.Core().Debug("xray: RemoveUsers fallback to restart", "reason", err)
		if err := x.startLocked(nc, kept, t); err != nil {
			return 0, err
		}
		return removed, nil
	}
	x.mu.Unlock()

	if err := x.retireAccounts(users); err != nil {
		return 0, x.incompleteUserUpdate(fmt.Errorf("retire users: %w", err))
	}
	ctx := context.Background()
	actualRemoved := 0
	var errs []string
	for _, u := range users {
		email := userEmail(u.ID)
		if err := um.RemoveUser(ctx, email); err != nil {
			if isXrayUserNotFoundErr(err) {
				nlog.Core().Debug("xray: RemoveUser skipped", "user", u.ID, "error", err)
				continue
			}
			nlog.Core().Warn("xray: RemoveUser failed", "user", u.ID, "error", err)
			errs = append(errs, fmt.Sprintf("user %d: %v", u.ID, err))
			continue
		}
		actualRemoved++
	}
	if len(errs) > 0 {
		return actualRemoved, x.incompleteUserUpdate(fmt.Errorf("xray remove users failed: %s", strings.Join(errs, "; ")))
	}

	x.mu.Lock()
	x.users = kept
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, kept)
	x.mu.Unlock()
	x.updateDispatcherLimits(kept)
	x.updateBandwidthLimits(kept)

	nlog.Core().Info("xray: users removed via UserManager", "removed", actualRemoved, "total", len(kept))
	return actualRemoved, nil
}

// UpdateUsers replaces the entire user set. If only speed/device limits
// changed, updates the dispatcher without restarting. Otherwise uses
// UserManager for hitless add/remove where supported.
func (x *Xray) UpdateUsers(users []model.UserSpec) (added, removed int, err error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	return x.updateUsersLocked(users)
}

func (x *Xray) updateUsersLocked(users []model.UserSpec) (added, removed int, err error) {
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, 0, fmt.Errorf("not running")
	}
	if len(users) == 0 {
		removed := len(x.users)
		x.mu.Unlock()
		x.stopLocked()
		return 0, removed, nil
	}
	if x.nativeUsersDirty {
		nc, tls := x.nodeConfig, x.tls
		x.mu.Unlock()
		return 0, 0, x.startLocked(nc, users, tls)
	}
	toAdd, toRemove := kernel.UserDiff(x.users, users)
	added, removed = len(toAdd), len(toRemove)

	if added == 0 && removed == 0 {
		// Only limits changed — update dispatcher without restart.
		x.users = slices.Clone(users)
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		x.updateBandwidthLimits(users)
		nlog.Core().Info("xray: limits updated, kernel unchanged")
		return 0, 0, nil
	}

	um, umErr := x.getUserManager()
	if umErr != nil {
		// Protocol doesn't support UserManager → full restart
		nc, t := x.nodeConfig, x.tls
		x.mu.Unlock()
		nlog.Core().Debug("xray: UpdateUsers fallback to restart", "reason", umErr)
		if err = x.startLocked(nc, users, t); err != nil {
			return 0, 0, err
		}
		return
	}

	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()

	prepared := make([]*protocol.MemoryUser, 0, len(toAdd))
	for _, u := range toAdd {
		account, err := toMemoryUser(proto, nc, u)
		if err != nil {
			return 0, 0, x.incompleteUserUpdate(errors.Join(fmt.Errorf("cannot prepare account for user %d", u.ID), x.retireAccounts(toRemove)))
		}
		prepared = append(prepared, account)
	}
	if err = x.replaceAccounts(um, toRemove, prepared); err != nil {
		return 0, 0, x.incompleteUserUpdate(err)
	}

	x.mu.Lock()
	x.users = slices.Clone(users)
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, users)
	x.mu.Unlock()
	x.updateDispatcherLimits(users)
	x.updateBandwidthLimits(users)

	nlog.Core().Info("xray: users updated via UserManager", "added", added, "removed", removed, "total", len(users))
	return
}

// A failed drain leaves an existing session unaccounted for. Stop the
// instance before reporting failure in that case.
func (x *Xray) retireAccounts(users []model.UserSpec) error {
	err := x.limitDispatcher.retireAccounts(users)
	if err != nil {
		x.stopLocked()
	}
	return err
}

func (x *Xray) incompleteUserUpdate(err error) error {
	x.nativeUsersDirty = true
	// Protocols without a credential gate cannot isolate a partial install.
	if x.limitDispatcher == nil || x.limitDispatcher.accounts == nil || (x.protocol != "vless" && (x.protocol != "shadowsocks" || strings.HasPrefix(x.nodeConfig.Cipher, "2022-"))) {
		x.stopLocked()
	}
	return errors.Join(kernel.ErrRosterReconciliation, err)
}

// replaceAccounts is called with lifecycleMu held. Only publish the new
// credentials after every requested native mutation has succeeded.
func (x *Xray) replaceAccounts(um xrayProxy.UserManager, toRemove []model.UserSpec, prepared []*protocol.MemoryUser) error {
	if err := x.retireAccounts(toRemove); err != nil {
		return fmt.Errorf("retire users: %w", err)
	}
	ctx := context.Background()

	// Remove first, then add (order matters for UUID changes on same ID)
	for _, u := range toRemove {
		email := userEmail(u.ID)
		if err := um.RemoveUser(ctx, email); err != nil {
			if isXrayUserNotFoundErr(err) {
				nlog.Core().Debug("xray: RemoveUser skipped in UpdateUsers", "user", u.ID, "error", err)
				continue
			}
			return fmt.Errorf("remove user %d: %w", u.ID, err)
		}
	}
	for _, account := range prepared {
		if err := um.AddUser(ctx, account); err != nil {
			return fmt.Errorf("install %s: %w", account.Email, err)
		}
	}
	x.limitDispatcher.publishAccounts(prepared)
	return nil
}

func isXrayUserNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "does not exist")
}

var _ kernel.Kernel = (*Xray)(nil)

// ─── Internal helpers ───────────────────────────────────────────────────────

// getUserManager extracts the UserManager from the running xray instance's
// inbound handler. Must be called with x.mu held.
// Returns error for protocols that don't support UserManager (socks, http).
func (x *Xray) getUserManager() (xrayProxy.UserManager, error) {
	if x.instance == nil {
		return nil, fmt.Errorf("instance is nil")
	}

	return instanceUserManager(x.instance, x.inboundTag)
}

func instanceUserManager(inst *xrayCore.Instance, tag string) (xrayProxy.UserManager, error) {
	im := inst.GetFeature(inbound.ManagerType())
	if im == nil {
		return nil, fmt.Errorf("inbound manager not available")
	}
	inboundMgr, ok := im.(inbound.Manager)
	if !ok {
		return nil, fmt.Errorf("inbound manager type assertion failed")
	}

	handler, err := inboundMgr.GetHandler(context.Background(), tag)
	if err != nil {
		return nil, fmt.Errorf("get handler %q: %w", tag, err)
	}

	gi, ok := handler.(xrayProxy.GetInbound)
	if !ok {
		return nil, fmt.Errorf("handler does not implement GetInbound")
	}

	um, ok := gi.GetInbound().(xrayProxy.UserManager)
	if !ok {
		return nil, fmt.Errorf("inbound %q does not support UserManager", tag)
	}

	return um, nil
}

// toMemoryUser converts a model.UserSpec into an xray protocol.MemoryUser for the
// given protocol. Each protocol needs a different Account type.
func toMemoryUser(proto string, nc *model.NodeSpec, u model.UserSpec) (*protocol.MemoryUser, error) {
	if u.UUID == "" {
		return nil, fmt.Errorf("empty %s credential for user %d", proto, u.ID)
	}
	email := userEmail(u.ID)
	mu := &protocol.MemoryUser{Email: email, Level: 0}

	switch proto {
	case "hysteria":
		account, err := (&hysteriaAccount.Account{Auth: u.UUID}).AsAccount()
		if err != nil {
			return nil, err
		}
		mu.Account = account
	case "vmess":
		id, err := uuid.ParseString(u.UUID)
		if err != nil {
			return nil, fmt.Errorf("invalid VMess credential for user %d", u.ID)
		}
		mu.Account = &vmess.MemoryAccount{
			ID:       protocol.NewID(id),
			Security: protocol.SecurityType_AUTO,
		}

	case "vless":
		id, err := uuid.ParseString(u.UUID)
		if err != nil {
			return nil, fmt.Errorf("invalid VLESS credential for user %d", u.ID)
		}
		account := &vless.MemoryAccount{
			ID:         protocol.NewID(id),
			Encryption: "none",
		}
		if nc.Flow != "" {
			account.Flow = nc.Flow
		}
		mu.Account = account

	case "trojan":
		mu.Account = &trojan.MemoryAccount{
			Password: u.UUID,
			Key:      trojanHexSha224(u.UUID),
		}

	case "shadowsocks":
		if strings.HasPrefix(nc.Cipher, "2022-blake3-") {
			// 2022-blake3 multi-user mode
			if u.UUID == "" {
				return nil, fmt.Errorf("empty SS2022 user key")
			}
			key := make([]byte, ss2022Methods[nc.Cipher].size)
			copy(key, u.UUID)
			mu.Account = &ss2022.MemoryAccount{Key: key}
		} else {
			// Traditional SS — build via getCipher path
			ct := parseCipherType(nc.Cipher)
			cipherObj, err := (&shadowsocks.Account{CipherType: ct, Password: u.UUID}).AsAccount()
			if err != nil {
				return nil, fmt.Errorf("build ss account: %w", err)
			}
			mu.Account = cipherObj
		}

	default:
		return nil, fmt.Errorf("protocol %q does not support MemoryUser", proto)
	}

	return mu, nil
}

// parseCipherType maps a cipher name string to the xray CipherType enum.
func parseCipherType(cipher string) shadowsocks.CipherType {
	switch strings.ToLower(cipher) {
	case "aes-128-gcm", "aead_aes_128_gcm":
		return shadowsocks.CipherType_AES_128_GCM
	case "aes-256-gcm", "aead_aes_256_gcm":
		return shadowsocks.CipherType_AES_256_GCM
	case "chacha20-ietf-poly1305", "chacha20-poly1305", "aead_chacha20_poly1305":
		return shadowsocks.CipherType_CHACHA20_POLY1305
	case "xchacha20-ietf-poly1305", "xchacha20-poly1305", "aead_xchacha20_poly1305":
		return shadowsocks.CipherType_XCHACHA20_POLY1305
	case "none", "plain":
		return shadowsocks.CipherType_UNKNOWN
	default:
		return shadowsocks.CipherType_UNKNOWN
	}
}

// trojanHexSha224 computes the SHA-224 hex key used by trojan protocol.
func trojanHexSha224(password string) []byte {
	// Replicates the exact logic from xray-core/proxy/trojan/config.go hexSha224
	h := sha256.New224()
	h.Write([]byte(password))
	buf := make([]byte, 56)
	hexEncode(buf, h.Sum(nil))
	return buf
}

// hexEncode is a minimal hex encoder (avoids importing encoding/hex).
func hexEncode(dst, src []byte) {
	const hextable = "0123456789abcdef"
	for i, v := range src {
		dst[i*2] = hextable[v>>4]
		dst[i*2+1] = hextable[v&0x0f]
	}
}

// SetResourceContext ties a node's wait for shared GeoData to its lifetime.
func (x *Xray) SetResourceContext(ctx context.Context) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.resourceCtx = ctx
}

// PreflightConfig validates available resources without downloading assets in
// the machine loop. Start obtains missing GEO databases before building every rule.
func PreflightConfig(cfg config.KernelConfig, spec *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	_, err := parseConfig(context.Background(), cfg, spec, users, tls, true)
	return err
}

// Xray resolves GEO paths through a process-wide environment variable during parsing.
var parseMu sync.Mutex

func parseConfig(ctx context.Context, cfg config.KernelConfig, spec *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert, preview bool) (*xrayCore.Config, error) {
	return parseBuiltConfig(ctx, cfg, spec, buildConfig(cfg, spec, users, tls), preview)
}

// CheckCustomConfig validates the native merged configuration without starting
// an inbound or downloading missing GEO assets.
func CheckCustomConfig(cfg config.KernelConfig, custom M) error {
	spec := &model.NodeSpec{Protocol: "socks", ServerPort: 1}
	built := buildWithCustom(cfg, spec, nil, kernel.TLSCert{}, custom)
	_, err := parseBuiltConfig(context.Background(), cfg, spec, built, true)
	return err
}

func parseBuiltConfig(ctx context.Context, cfg config.KernelConfig, spec *model.NodeSpec, built M, preview bool) (*xrayCore.Config, error) {
	routing, _ := built["routing"].(M)
	rules, _ := routing["rules"].([]M)
	var needIP, needSite bool
	for _, rule := range rules {
		ip, site := nativeGeoNeeds(rule)
		needIP = needIP || ip
		needSite = needSite || site
	}
	if needIP || needSite {
		if preview {
			_, ipErr := os.Stat(filepath.Join(cfg.GeoDataDir, "geoip.dat"))
			_, siteErr := os.Stat(filepath.Join(cfg.GeoDataDir, "geosite.dat"))
			routing["rules"] = slices.DeleteFunc(rules, func(rule M) bool {
				ip, site := nativeGeoNeeds(rule)
				return (ip && os.IsNotExist(ipErr)) || (site && os.IsNotExist(siteErr))
			})
		} else if err := geodata.EnsureContext(ctx, cfg.GeoDataDir, needIP, needSite, "xray"); err != nil {
			return nil, fmt.Errorf("prepare routing data: %w", err)
		}
	}
	data, err := marshalBuiltConfig(built, spec)
	if err != nil {
		return nil, err
	}
	parseMu.Lock()
	defer parseMu.Unlock()
	if needIP || needSite {
		const assetEnv = "XRAY_LOCATION_ASSET"
		if preview {
			if previous, ok := os.LookupEnv(assetEnv); ok {
				defer os.Setenv(assetEnv, previous)
			} else {
				defer os.Unsetenv(assetEnv)
			}
		}
		if err := os.Setenv(assetEnv, cfg.GeoDataDir); err != nil {
			return nil, err
		}
	}
	parsed, err := serial.LoadJSONConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("parse xray config: %w", err)
	}
	return parsed, nil
}

// marshalConfig builds the xray JSON config and returns the raw bytes.
func marshalConfig(cfg config.KernelConfig, nc *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) ([]byte, error) {
	return marshalBuiltConfig(buildConfig(cfg, nc, users, tls), nc)
}

func marshalBuiltConfig(cfgMap M, nc *model.NodeSpec) ([]byte, error) {
	if in, _ := cfgMap["inbounds"].([]M); len(in) == 0 {
		return nil, fmt.Errorf("xray cannot construct an inbound for %s version %d", nc.Protocol, nc.Version)
	}
	data, err := json.MarshalIndent(cfgMap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	nlog.Core().Debug("xray config generated", "len", len(data))
	return data, nil
}

// startWithTimeout runs instance.Start() with a bounded deadline.
func startWithTimeout(inst *xrayCore.Instance, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- inst.Start() }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("start xray: %w", err)
		}
		return nil
	case <-time.After(timeout):
		go inst.Close()
		return fmt.Errorf("start xray: timeout after %v", timeout)
	}
}

// aggregateStats is a fallback path that reads xray's built-in stats counters
// when LimitDispatcher is not available. Returns per-user cumulative traffic.
// Must be called with x.mu held.
func (x *Xray) aggregateStats() (map[int][2]int64, error) {
	sm := x.instance.GetFeature(stats.ManagerType())
	if sm == nil {
		return nil, nil
	}
	if mgr, ok := sm.(interface {
		VisitCounters(func(string, stats.Counter) bool)
	}); ok {
		mgr.VisitCounters(func(name string, counter stats.Counter) bool {
			email, direction, ok := strings.Cut(name, ">>>traffic>>>")
			const prefix = "user>>>user@"
			if !ok || !strings.HasPrefix(email, prefix) {
				return true
			}
			id, err := strconv.Atoi(email[len(prefix):])
			if err != nil || id <= 0 {
				return true
			}
			cum := x.cumTraffic[id]
			switch direction {
			case "uplink":
				cum[0] += counter.Set(0)
			case "downlink":
				cum[1] += counter.Set(0)
			default:
				return true
			}
			if cum != [2]int64{} {
				x.cumTraffic[id] = cum
			}
			return true
		})
		return maps.Clone(x.cumTraffic), nil
	}
	mgr, ok := sm.(stats.Manager)
	if !ok {
		return nil, nil
	}

	for _, u := range x.users {
		email := userEmail(u.ID)

		var dUp, dDown int64
		if c := mgr.GetCounter(fmt.Sprintf("user>>>%s>>>traffic>>>uplink", email)); c != nil {
			dUp = c.Set(0)
		}
		if c := mgr.GetCounter(fmt.Sprintf("user>>>%s>>>traffic>>>downlink", email)); c != nil {
			dDown = c.Set(0)
		}

		if dUp > 0 || dDown > 0 {
			cum := x.cumTraffic[u.ID]
			cum[0] += dUp
			cum[1] += dDown
			x.cumTraffic[u.ID] = cum
		}

	}
	return maps.Clone(x.cumTraffic), nil
}

// updateBandwidthLimits configures the patched xray-core bandwidth feature
// with per-user speed limits in bytes per second.
func (x *Xray) updateBandwidthLimits(users []model.UserSpec) {
	x.mu.Lock()
	inst := x.instance
	fn := x.speedLimitFunc
	if users == nil {
		users = x.users
	}
	x.mu.Unlock()
	x.installBandwidth(inst, users, fn)
}

func (x *Xray) installBandwidth(inst *xrayCore.Instance, users []model.UserSpec, fn func(string) *rate.Limiter) {
	if inst == nil {
		return
	}
	feat := inst.GetFeature(featurebandwidth.ManagerType())
	if feat == nil {
		return
	}
	bm, ok := feat.(featurebandwidth.Manager)
	if !ok {
		return
	}
	// Preserve mappings for unchanged users throughout the update. Resetting
	// the entire manager briefly removes their caps on otherwise idle reloads.
	next := make(map[string]struct{}, len(users))
	for _, u := range users {
		email := userEmail(u.ID)
		next[email] = struct{}{}
		if fn != nil {
			bm.SetUserLimiter(email, fn(u.UUID))
			continue
		}
		bps := int64(u.SpeedLimit) * 1_000_000 / 8
		bm.SetUserLimit(email, bps)
	}
	for email := range x.bandwidthEmails {
		if _, ok := next[email]; !ok {
			bm.SetUserLimiter(email, nil)
		}
	}
	x.bandwidthEmails = next
}

// updateDispatcherLimits configures the LimitDispatcher with per-user
// device-limit admission metadata only. Speed limits are enforced by the
// patched xray-core bandwidth feature.
func (x *Xray) updateDispatcherLimits(users []model.UserSpec) {
	x.mu.Lock()
	ld := x.limitDispatcher
	x.mu.Unlock()
	if ld == nil {
		return
	}

	emailToUID := make(map[string]int, len(users)*2)
	deviceLimits := make(map[string]int)

	for _, u := range users {
		email := userEmail(u.ID)
		emailToUID[email] = u.ID
		emailToUID[u.UUID] = u.ID
		if u.DeviceLimit > 0 {
			deviceLimits[email] = u.DeviceLimit
			deviceLimits[u.UUID] = u.DeviceLimit
		}
	}

	ld.UpdateLimits(emailToUID, deviceLimits, nil)
}

// xrayCreationMu serialises xrayCore.New() + globalLimitDispatcher capture
// so that concurrent Xray instances in multi-node mode each capture their
// own LimitDispatcher.
var xrayCreationMu sync.Mutex
