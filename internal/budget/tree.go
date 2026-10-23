// Package budget is the runtime hierarchical TokenGroup tree — the core
// primitive of tokenctl. It exists as a separate package from proxy so that:
//
//   - the proxy can be tested in isolation against a stub Tree,
//   - the arbiter goroutine (see preempt.go) owns its own ticker without
//     entangling the proxy's request hot path,
//   - persistence (consumed counters, audit log) can attach via a narrow
//     state.Persister contract instead of dragging BoltDB into the proxy.
//
// The tree is built once from a config.Config and is safe for concurrent use
// from many proxy goroutines. Each node tracks a windowed consumed counter
// that resets when the configured Window elapses; the per-request Admission
// is the bridge between an in-flight HTTP call and the leaf it was attributed
// to.
//
// m2_tree_weight uses Admit to enforce soft-throttle (>= soft_throttle_at)
// and hard-deny (>= 1.0) on every ancestor on the path leaf->root + the
// optional wallet ceiling. m3_preempt_arb adds the arbiter goroutine that
// cancels low-weight in-flight admissions when a higher-weight sibling needs
// headroom; preemption is exposed via Admission.Context() so the proxy can
// (in a future polish step) abort the upstream call.
package budget

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/SuperMarioYL/tokenctl/internal/config"
	"github.com/SuperMarioYL/tokenctl/internal/proxy"
)

// Tree.Admit error sentinels — re-exported from proxy so callers in this
// package can return them without importing proxy explicitly at the call site.
// proxy owns the canonical declarations (see internal/proxy/proxy.go) because
// it is also the package that translates them into HTTP responses.
var (
	ErrUnknownKey = proxy.ErrUnknownKey
	ErrThrottled  = proxy.ErrThrottled
	ErrDenied     = proxy.ErrDenied
	ErrTierDenied = proxy.ErrTierDenied
)

// defaultReserveEstimate is the conservative per-request in-flight token
// estimate held against budgets at admission time
// (fix-admit-check-then-act-overshoot). It is large enough that a burst of
// concurrent admissions reflects pending spend rather than admitting them all
// at consumed≈0, but small enough that a single request against a generous
// budget still admits. Tunable via Tree.SetReserveEstimate.
const defaultReserveEstimate int64 = 8000

// State describes the optional persistence hook the tree calls into on every
// counter mutation. The store package (polish stage) implements it; passing
// nil is supported for in-memory runs (tests, dry-runs) and is the default
// when the BoltDB file is unavailable.
//
// LoadCounter is consulted once per node at NewTree time. SaveCounter is
// called best-effort after every successful attribution; failures are logged
// at the arbiter tick and never block admission. AppendAudit records a
// terminal event for the request — admit / deny / throttle / preempt /
// release — so audit log reconstruction is possible from BoltDB alone.
type State interface {
	LoadCounter(group string) (consumed int64, windowStart time.Time, err error)
	SaveCounter(group string, consumed int64, windowStart time.Time) error
	AppendAudit(event AuditEvent) error
}

// AuditEvent is the structured record persisted per request lifecycle event.
type AuditEvent struct {
	At        time.Time `json:"at"`
	Kind      string    `json:"kind"` // admit | deny | throttle | preempt | release
	Group     string    `json:"group"`
	Provider  string    `json:"provider,omitempty"`
	Model     string    `json:"model,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	InTokens  int64     `json:"in_tokens,omitempty"`
	OutTokens int64     `json:"out_tokens,omitempty"`
}

// Tree is the runtime budget tree.
//
// Construct with NewTree, call Close to stop the arbiter. Implements
// proxy.Tree and prometheus.Collector. Safe for concurrent use; node-level
// locks keep per-leaf updates contention-free except where parent invariants
// must be checked.
type Tree struct {
	root       *node
	flat       []*node
	leafByPath map[string]*node
	leafByKey  map[string]*node

	walletBudget  *config.TokenBudget
	walletWindowD time.Duration

	// reserveEstimate is the per-request in-flight token estimate counted
	// against budgets at admission time so a swarm of concurrent agents that
	// each admit at consumed≈0 cannot collectively overshoot the hard ceiling
	// before their tokens are credited asynchronously
	// (fix-admit-check-then-act-overshoot). Reservations are drawn down as the
	// real tokens stream in and fully released on Release.
	reserveEstimate int64

	state State

	// admitMu closes the check-then-act window in Admit: the hard-deny gate
	// reads effectiveLoad, and the matching reservation is only placed later
	// (after the wallet gate, soft-throttle checks and Admission allocation).
	// Without holding one lock across check + reserve, N concurrent Admits can
	// all observe load < budget before any reservation lands and overshoot the
	// hard ceiling by a scheduling-dependent, unbounded amount — reproduced at
	// 2.5x the ceiling under -race contention and twice in CI
	// (fix-admit-gate-check-reserve-race). Holding admitMu from the first gate
	// read to Admit's return makes each admitted request's reservation visible
	// to every subsequent gate read, bounding the overshoot deterministically
	// to the single in-flight request's own attribReserve. This adds no new
	// serialization class: Admit already runs a synchronous appendAudit bbolt
	// write tx (serialized process-wide) per call, and no other path
	// (Release/attribute/arbiter) acquires admitMu.
	admitMu sync.Mutex

	// log is the tree's structured logger. Admission lifecycle audit appends
	// are synchronous (the store's AppendAudit runs a bbolt write tx); when that
	// tx fails the event is lost forever unless the failure is surfaced here,
	// so the operator has a signal that audit events are being dropped
	// (fix-audit-append-error-silently-swallowed). Defaults to slog.Default().
	log *slog.Logger

	mu             sync.Mutex
	walletConsumed int64
	// walletReserved mirrors walletConsumed for in-flight admissions: the sum
	// of per-request reserve estimates not yet credited to walletConsumed. The
	// wallet admission gate compares walletConsumed + walletReserved against
	// the ceiling so a concurrent swarm can't all pass at walletConsumed≈0 and
	// overshoot the org cap (fix-wallet-admit-gate-has-no-in-flight-reservation).
	walletReserved    int64
	walletWindowStart time.Time
	providerConsumed  map[string]int64
	// tierConsumed holds the per-model-tier windowed consumed counter + reserved
	// in-flight estimate, keyed by tier name. Populated by SetModelTiers.
	// Each tier with a budget_tokens_per_window sub-ceiling is hard-enforced
	// independently of the node's flat token budget (feat_model_tier_override).
	tiers          []*tierState
	tierByName     map[string]*tierState
	inFlightCount  int64
	deniesTotal    atomic.Int64
	throttlesTotal atomic.Int64
	preemptsTotal  atomic.Int64
	// auditWriteFailures counts audit events lost to AppendAudit errors. The
	// store's AppendAudit is a synchronous bbolt write tx that can fail on
	// disk-full, a transient bbolt error, or a closed DB; without this counter
	// the failure was silently swallowed (the old `_ = t.state.AppendAudit(e)`)
	// and the audit log the `tokenctl export` reconciler depends on blanked
	// with no operator signal (fix-audit-append-error-silently-swallowed).
	// Surfaced as tokenctl_audit_write_failures_total.
	auditWriteFailures atomic.Int64

	arb *arbiter

	descConsumed      *prometheus.Desc
	descBudget        *prometheus.Desc
	descInFlight      *prometheus.Desc
	descWallet        *prometheus.Desc
	descDenies        *prometheus.Desc
	descThrottle      *prometheus.Desc
	descPreempts      *prometheus.Desc
	descAuditFailures *prometheus.Desc
}

// node is the runtime counterpart of config.GroupConfig.
//
// Held state: consumed (current-window total), windowStart (when this window
// began), inFlight (the set of live admissions attributed to this subtree),
// and three lifetime counters used for prometheus + snapshot.
type node struct {
	name     string
	path     string
	weight   int
	budget   *config.TokenBudget
	windowD  time.Duration
	parent   *node
	children []*node

	// resetPolicy + carry implement feat_budget_reset_policy. resetPolicy is
	// the per-node rollover policy (hard | rollover | grace). carry is the
	// transient headroom bump carried into the current window from the prior
	// window's unspent budget (one-window only, not re-baselined); it offsets
	// effectiveLoad so the carry is consumed before the window's ceiling.
	resetPolicy *config.ResetPolicy
	graceD      time.Duration
	carry       int64

	mu          sync.Mutex
	consumed    int64
	reserved    int64 // sum of in-flight per-request estimates not yet credited
	windowStart time.Time
	inFlight    map[*Admission]struct{}
	denies      int64
	throttles   int64
	preempts    int64
}

// Admission is the per-request ticket Tree.Admit returns. It carries:
//
//   - the leaf the request was attributed to
//   - a context cancelled when the arbiter preempts the request OR when
//     Release is called — wiring it into the upstream call lets m3 abort
//     mid-flight
//   - the running input/output token totals (for the audit log on Release)
type Admission struct {
	tree     *Tree
	leaf     *node
	provider string
	chain    []*node // leaf .. root (deepest first)
	model    string
	tier     *tierState

	startedAt time.Time

	// reservation is the per-request in-flight token estimate held on every
	// node in chain at admission time (fix-admit-check-then-act-overshoot). As
	// real tokens stream in they are credited to consumed and an equal amount
	// is drawn down from the reservation, so a node's effective load
	// (consumed+reserved) never under-counts an in-flight burst. reservedLeft
	// tracks the still-held portion; it is released on the final reconcile in
	// Release().
	reservation  int64
	reservedLeft atomic.Int64
	// tierReservedLeft mirrors reservedLeft for the per-tier in-flight estimate
	// so a concurrent Opus swarm cannot overshoot the tier ceiling before its
	// tokens are credited (feat_model_tier_override). Only placed when the
	// admission's tier has a sub-ceiling.
	tierReservedLeft atomic.Int64

	mu  sync.Mutex
	in  int64
	out int64

	preempted atomic.Bool
	released  atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc
}

// Model returns the parsed request model attributed to this admission, if any.
func (a *Admission) Model() string { return a.model }

// tierState is the runtime per-model-tier counter. A tier with budget>0 is
// hard-enforced independently of any node's flat token budget
// (feat_model_tier_override); costMult scales the attributed token count so an
// Opus-class session (~10x Haiku per token) consumes budget proportionate to
// its cost. Each tier carries its own window + reserved-in-flight estimate so
// a concurrent Opus swarm cannot collectively overshoot the tier ceiling.
type tierState struct {
	name     string
	re       *regexp.Regexp
	costMult float64
	budget   int64 // 0 = no per-tier sub-ceiling
	windowD  time.Duration
	// softThrottleAt is the tier's configured soft-throttle fraction (defaults
	// to 0.8 at config load). SetModelTiers copies it from
	// BudgetTokensPerWindow.SoftThrottleAt so Admit's tier soft-throttle path
	// can honour it — without this copy the value was validated + defaulted
	// at config load and then silently dropped (fix-tier-soft-throttle-at-
	// silently-ignored). 0 means "no soft-throttle on this tier" (hard-deny
	// only), guarding against a tier constructed without the default.
	softThrottleAt float64

	mu          sync.Mutex
	consumed    int64
	reserved    int64
	windowStart time.Time
	denies      int64
	throttles   int64
}

// tierCounterKey is the stable store key for a model-tier's windowed counter.
// Mirrors the node path + "__wallet__" naming so the tier counter round-trips
// through SaveCounter / LoadCounter the same way (node path = group, wallet =
// "__wallet__", tier = "__tier__"+name). Used in attribute(), SetModelTiers,
// and flushAll() so a crash mid-window no longer resets the tier hard cap
// (fix-tier-counter-not-persisted-across-restart).
func tierCounterKey(name string) string { return "__tier__" + name }

// maybeRolloverLocked resets the tier window against now if elapsed. The caller
// MUST hold ts.mu. Reservations are NOT zeroed on rollover (an in-flight
// request straddling a boundary still holds real headroom).
func (ts *tierState) maybeRolloverLocked(now time.Time) {
	if ts.windowD > 0 && now.Sub(ts.windowStart) >= ts.windowD {
		ts.consumed = 0
		ts.windowStart = now
	}
}

func (ts *tierState) effectiveLoad(now time.Time) (int64, time.Time) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.maybeRolloverLocked(now)
	load := ts.consumed + ts.reserved
	if load < 0 {
		load = 0
	}
	return load, ts.windowStart
}

func (ts *tierState) bumpDenies() {
	ts.mu.Lock()
	ts.denies++
	ts.mu.Unlock()
}

func (ts *tierState) bumpThrottles() {
	ts.mu.Lock()
	ts.throttles++
	ts.mu.Unlock()
}

// NewTree builds the runtime tree from a GroupConfig and attaches optional
// persistence + arbiter.
//
// The signature deliberately takes only the GroupConfig (not the whole
// Config) so the proxy can build a tree against a synthesised hierarchy in
// tests without a full on-disk config. API key bindings and the wallet
// ceiling are wired separately via Bind and SetWallet — the caller (main.go
// + the store package's restore step) iterates config.APIKeys and
// config.Wallet at boot.
//
// state may be nil; if non-nil and it satisfies the State interface,
// counters are restored at boot and audit events are appended on every
// admission outcome. The arbiter goroutine starts immediately and runs until
// Close.
func NewTree(root *config.GroupConfig, state any) (*Tree, error) {
	if root == nil {
		return nil, fmt.Errorf("budget: nil group config")
	}
	t := &Tree{
		leafByPath:       map[string]*node{},
		leafByKey:        map[string]*node{},
		providerConsumed: map[string]int64{},
		tierByName:       map[string]*tierState{},
		reserveEstimate:  defaultReserveEstimate,
		log:              slog.Default().With("subsystem", "budget"),
	}
	if s, ok := state.(State); ok {
		t.state = s
	}

	rootNode, err := t.buildNode(root, nil, "")
	if err != nil {
		return nil, err
	}
	t.root = rootNode
	t.collectFlat(rootNode)
	t.collectLeaves(rootNode)

	t.initPromDescs()
	t.arb = newArbiter(t, defaultArbiterTick)
	t.arb.start()

	return t, nil
}

// Bind associates an inbound API key with a leaf path (the dotted group
// path, e.g. "acme.team-platform.alice"). Returns an error if the path is
// not a leaf or the key is already bound to a different leaf.
//
// Idempotent for the same (key, group) pair so a config reload that re-binds
// unchanged keys is a no-op.
func (t *Tree) Bind(apiKey, group string) error {
	leaf, ok := t.leafByPath[group]
	if !ok {
		return fmt.Errorf("budget: group %q is not a leaf in the tree", group)
	}
	if existing, dup := t.leafByKey[apiKey]; dup {
		if existing == leaf {
			return nil
		}
		return fmt.Errorf("budget: api_key already bound to %q", existing.path)
	}
	t.leafByKey[apiKey] = leaf
	return nil
}

// BindAll is a convenience that calls Bind for each entry; the first error
// stops the loop.
func (t *Tree) BindAll(bindings []config.APIKeyBinding) error {
	for _, b := range bindings {
		if err := t.Bind(b.Key, b.Group); err != nil {
			return err
		}
	}
	return nil
}

// SetWallet attaches the org-level aggregate ceiling enforced across all
// providers. Call before Admit fires; the arbiter picks up the wallet
// budget on its next tick.
func (t *Tree) SetWallet(w *config.WalletConfig) error {
	if w == nil || w.Budget == nil {
		return nil
	}
	d, err := time.ParseDuration(w.Budget.Window)
	if err != nil {
		return fmt.Errorf("budget: parse wallet.window: %w", err)
	}
	t.walletBudget = w.Budget
	t.walletWindowD = d
	t.walletWindowStart = time.Now()
	if t.state != nil {
		c, ws, lerr := t.state.LoadCounter("__wallet__")
		if lerr == nil && !ws.IsZero() {
			t.walletConsumed = c
			t.walletWindowStart = ws
		}
	}
	return nil
}

// SetReserveEstimate overrides the per-request in-flight token estimate held
// against budgets at admission time (fix-admit-check-then-act-overshoot). A
// value <= 0 disables reservation (reverting to the legacy check-then-act
// behaviour). Call before Admit fires.
func (t *Tree) SetReserveEstimate(n int64) {
	if n < 0 {
		n = 0
	}
	t.reserveEstimate = n
}

// SetModelTiers compiles the config's model_tiers block into the runtime tier
// resolvers + per-tier windowed counters. Each tier maps a regex on the parsed
// request `model` field to a cost_multiplier (scales attributed tokens so
// Opus-class spend counts ~10x Haiku) and/or a budget_tokens_per_window
// sub-ceiling enforced as a hard 429 independently of the node's flat budget.
// Call before Admit fires. Safe to call once; calling again replaces the set.
func (t *Tree) SetModelTiers(tiers []config.ModelTier) error {
	out := make([]*tierState, 0, len(tiers))
	byName := map[string]*tierState{}
	now := time.Now()
	for _, mt := range tiers {
		re, err := regexp.Compile(mt.Pattern)
		if err != nil {
			return fmt.Errorf("budget: tier %q pattern %q: %w", mt.Name, mt.Pattern, err)
		}
		mult := mt.CostMultiplier
		if mult <= 0 {
			mult = 1.0
		}
		ts := &tierState{
			name:        mt.Name,
			re:          re,
			costMult:    mult,
			windowStart: now,
		}
		if mt.BudgetTokensPerWindow != nil {
			d, err := time.ParseDuration(mt.BudgetTokensPerWindow.Window)
			if err != nil {
				return fmt.Errorf("budget: tier %q window: %w", mt.Name, err)
			}
			ts.budget = mt.BudgetTokensPerWindow.Tokens
			ts.windowD = d
			// Copy SoftThrottleAt so Admit's tier soft-throttle path can honour
			// it. Without this the value was validated + defaulted at config
			// load and then silently dropped here — an operator who set
			// soft_throttle_at: 0.5 on an Opus tier had it accepted, validated
			// and discarded (fix-tier-soft-throttle-at-silently-ignored).
			ts.softThrottleAt = mt.BudgetTokensPerWindow.SoftThrottleAt
		}
		// Restore the per-tier windowed counter from the store so a crash /
		// SIGKILL / OOM / deployment mid-window no longer zeroes the tier hard
		// cap and silently allows up to ~2x the intended per-window spend. The
		// node chain already does this in buildNode (lines 499-505); the tier
		// counter is the ONLY budget counter not durable across restarts
		// without this call (fix-tier-counter-not-persisted-across-restart).
		// As in buildNode, a stored window that has since elapsed is restored
		// and then lazily rolled over to 0 by maybeRolloverLocked on first
		// access, so a stale window is harmless.
		if t.state != nil {
			if c, ws, lerr := t.state.LoadCounter(tierCounterKey(mt.Name)); lerr == nil && !ws.IsZero() {
				ts.consumed = c
				ts.windowStart = ws
			}
		}
		out = append(out, ts)
		byName[mt.Name] = ts
	}
	t.tiers = out
	t.tierByName = byName
	return nil
}

// resolveTier returns the first tier whose pattern matches model, or nil.
func (t *Tree) resolveTier(model string) *tierState {
	if model == "" || len(t.tiers) == 0 {
		return nil
	}
	for _, ts := range t.tiers {
		if ts.re.MatchString(model) {
			return ts
		}
	}
	return nil
}

// TierStat is a read-only view of one model-tier's windowed counter, used by
// `tokenctl top` / Snapshot and the export reconciler so cost-multiplied
// attribution is observable independently of the node's flat budget.
type TierStat struct {
	Name           string `json:"name"`
	BudgetTokens   int64  `json:"budget_tokens,omitempty"`
	ConsumedTokens int64  `json:"consumed_tokens"`
	InFlight       int64  `json:"in_flight"`
}

// TierStats returns a stable, JSON-ready view of every configured tier's
// current-window consumed + reserved (the cost-multiplied attribution).
func (t *Tree) TierStats() []TierStat {
	now := time.Now()
	out := make([]TierStat, 0, len(t.tiers))
	for _, ts := range t.tiers {
		ts.mu.Lock()
		ts.maybeRolloverLocked(now)
		c := ts.consumed
		r := ts.reserved
		ts.mu.Unlock()
		stat := TierStat{Name: ts.name, ConsumedTokens: c, InFlight: r}
		if ts.budget > 0 {
			stat.BudgetTokens = ts.budget
		}
		out = append(out, stat)
	}
	return out
}

// buildNode recursively materialises a GroupConfig into a node + collects the
// dotted path.
func (t *Tree) buildNode(g *config.GroupConfig, parent *node, parentPath string) (*node, error) {
	path := g.Name
	if parentPath != "" {
		path = parentPath + "." + g.Name
	}
	n := &node{
		name:        g.Name,
		path:        path,
		weight:      g.Weight,
		budget:      g.Budget,
		parent:      parent,
		resetPolicy: g.ResetPolicy,
		inFlight:    map[*Admission]struct{}{},
		windowStart: time.Now(),
	}
	if g.Budget != nil {
		d, err := time.ParseDuration(g.Budget.Window)
		if err != nil {
			return nil, fmt.Errorf("budget: parse window for %s: %w", path, err)
		}
		n.windowD = d
	}
	// Parse the grace-period duration once at build time so the hot rollover
	// path stays allocation-free (feat_budget_reset_policy).
	if n.resetPolicy != nil && n.resetPolicy.Mode == "grace" && n.resetPolicy.GracePeriod != "" {
		d, err := time.ParseDuration(n.resetPolicy.GracePeriod)
		if err != nil {
			return nil, fmt.Errorf("budget: parse grace_period for %s: %w", path, err)
		}
		n.graceD = d
	}
	if t.state != nil {
		c, ws, err := t.state.LoadCounter(path)
		if err == nil && !ws.IsZero() {
			n.consumed = c
			n.windowStart = ws
		}
	}
	for _, child := range g.Children {
		c, err := t.buildNode(child, n, path)
		if err != nil {
			return nil, err
		}
		n.children = append(n.children, c)
	}
	return n, nil
}

func (t *Tree) collectFlat(n *node) {
	t.flat = append(t.flat, n)
	for _, c := range n.children {
		t.collectFlat(c)
	}
}

func (t *Tree) collectLeaves(n *node) {
	if len(n.children) == 0 {
		t.leafByPath[n.path] = n
		return
	}
	for _, c := range n.children {
		t.collectLeaves(c)
	}
}

// Close stops the arbiter goroutine and flushes any pending state. Safe to
// call multiple times.
func (t *Tree) Close() error {
	if t.arb != nil {
		t.arb.shutdown()
	}
	if t.state != nil {
		t.flushAll()
	}
	return nil
}

func (t *Tree) flushAll() {
	for _, n := range t.flat {
		n.mu.Lock()
		c, ws := n.consumed, n.windowStart
		n.mu.Unlock()
		_ = t.state.SaveCounter(n.path, c, ws)
	}
	if t.walletBudget != nil {
		t.mu.Lock()
		c, ws := t.walletConsumed, t.walletWindowStart
		t.mu.Unlock()
		_ = t.state.SaveCounter("__wallet__", c, ws)
	}
	// Persist per-tier windowed counters for symmetry with the node + wallet
	// paths so a graceful Close survives a subsequent restart mid-window too
	// (fix-tier-counter-not-persisted-across-restart). Idempotent; no-op when
	// no model_tiers are configured.
	for _, ts := range t.tiers {
		ts.mu.Lock()
		c, ws := ts.consumed, ts.windowStart
		ts.mu.Unlock()
		_ = t.state.SaveCounter(tierCounterKey(ts.name), c, ws)
	}
}

// ---------------------------------------------------------------------------
// Admission path
// ---------------------------------------------------------------------------

// Admit pins an inbound API key to its leaf, walks the leaf->root chain
// (plus optional wallet) and enforces budget thresholds. The returned ticket
// must have Release() called exactly once.
//
// model is the parsed request `model` field (e.g. "claude-opus-4-..."). When
// the config declares a model_tiers block, Admit resolves the request's tier
// and (a) applies the tier's cost_multiplier to attributed tokens so an
// Opus-class session consumes budget proportionate to its cost, (b) hard-denies
// at X-TokenCtl-Reason: budget_exceeded_tier when the tier's own sub-ceiling is
// crossed — independently of the leaf's parent budget, and (c) soft-throttles
// at the tier's soft_throttle_at fraction, mirroring the node + wallet paths so
// an operator-set tier throttle actually surfaces a Retry-After instead of
// being silently dropped (feat_model_tier_override). Pass "" when no model is
// available; no tier applies and behaviour is identical to the pre-v0.9.0
// flat-budget path.
func (t *Tree) Admit(apiKey, provider, model string) (proxy.Admission, error) {
	leaf, ok := t.leafByKey[apiKey]
	if !ok {
		t.appendAudit(AuditEvent{At: time.Now(), Kind: "deny", Reason: "unknown_key", Provider: provider, Model: model})
		return nil, ErrUnknownKey
	}

	chain := chainToRoot(leaf)
	now := time.Now()
	reserve := t.reserveEstimate
	tier := t.resolveTier(model)

	// The reservation is held in attributed-token units so a tier with a
	// cost_multiplier reserves a proportionate share against the node + wallet
	// + tier ceilings (an Opus request with mult=10 reserves 10x the raw
	// estimate, matching the 10x credits it will attract).
	attribReserve := reserve
	if tier != nil && tier.costMult != 1.0 {
		attribReserve = int64(math.Round(float64(reserve) * tier.costMult))
	}

	// Tier sub-ceiling hard-deny. Enforced BEFORE the node chain so an Opus
	// swarm on a leaf whose parent budget has room is hard-denied at the tier
	// ceiling while sibling Haiku traffic on the same leaf keeps flowing
	// (feat_model_tier_override). The admitMu gate is held from here to
	// Admit's return so every gate read below sees the reservations placed by
	// admissions that already passed (fix-admit-gate-check-reserve-race).
	t.admitMu.Lock()
	defer t.admitMu.Unlock()

	if tier != nil && tier.budget > 0 {
		// Compare the observed tier load against the ceiling WITHOUT adding
		// this request's own reserve, exactly as the node chain below does
		// (load >= n.budget.Tokens). Adding attribReserve here made the gate
		// stricter than every other ceiling in two visible ways
		// (fix-tier-reserve-gate-fail-closed): a tier whose budget was
		// <= attribReserve denied EVERY request forever, including the first
		// one at zero usage (tl=0, so 0+attribReserve >= budget already held —
		// the shipped default reserve of 8000 meant any tier budget under
		// 8000*cost_multiplier was permanently closed, with no config knob to
		// change it), and a larger tier fired early at budget-attribReserve
		// instead of at the ceiling the operator configured. The reservation
		// placed on the tier below (under admitMu) is what bounds the next
		// admission, so the overshoot stays deterministically at most this
		// request's own grant — the same bound the node chain documents.
		tl, _ := tier.effectiveLoad(now)
		if tl >= tier.budget {
			tier.bumpDenies()
			t.deniesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "deny", Reason: "budget_exceeded_tier", Group: leaf.path, Provider: provider, Model: model})
			return nil, ErrTierDenied
		}
	}

	// Hard-deny + soft-throttle pre-checks on every ancestor. Hard wins over
	// soft (deny is final), so we run all hard checks first.
	//
	// The comparison uses effectiveLoad (consumed + reserved - carry) plus this
	// request's own reserve estimate, so N concurrent agents that all admit at
	// consumed≈0 cannot collectively blow past the hard ceiling before their
	// tokens are credited asynchronously
	// (fix-admit-check-then-act-overshoot). All checks read against one now so
	// a window boundary can't make different ancestors disagree
	// (fix-uncoordinated-window-reset-breaks-rollup). The carry offset
	// (feat_budget_reset_policy) lets a node spend its rolled-over headroom
	// before the ceiling bites.
	for _, n := range chain {
		if n.budget == nil {
			continue
		}
		load, _ := n.effectiveLoad(now)
		if load >= n.budget.Tokens {
			n.bumpDenies()
			t.deniesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "deny", Reason: "budget_exceeded", Group: n.path, Provider: provider, Model: model})
			return nil, ErrDenied
		}
	}
	if t.walletBudget != nil {
		wl, _ := t.walletEffectiveLoad(now)
		if wl >= t.walletBudget.Tokens {
			t.deniesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "deny", Reason: "wallet_exceeded", Provider: provider, Model: model})
			return nil, ErrDenied
		}
	}

	// Soft-throttle pre-checks: hard-deny has already run across the tier +
	// node chain + wallet above, so "hard wins over soft" holds. The tier
	// soft-throttle mirrors the node loop: an operator who sets
	// soft_throttle_at: 0.5 on an Opus tier gets a Retry-After throttle at 50%
	// instead of sibling agents running straight to the 100% hard cap with no
	// signal — the same asymmetry the node + wallet paths already close
	// (fix-tier-soft-throttle-at-silently-ignored). softThrottleAt==0 (a tier
	// constructed without the 0.8 default) skips the check so it cannot
	// always-throttle at frac>=0.
	if tier != nil && tier.budget > 0 && tier.softThrottleAt > 0 {
		tl, _ := tier.effectiveLoad(now)
		if frac(tl, tier.budget) >= tier.softThrottleAt {
			tier.bumpThrottles()
			t.throttlesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "throttle", Reason: "soft_throttle_tier", Group: leaf.path, Provider: provider, Model: model})
			return nil, ErrThrottled
		}
	}

	for _, n := range chain {
		if n.budget == nil {
			continue
		}
		load, _ := n.effectiveLoad(now)
		if frac(load, n.budget.Tokens) >= n.budget.SoftThrottleAt {
			n.bumpThrottles()
			t.throttlesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "throttle", Reason: "soft_throttle", Group: n.path, Provider: provider, Model: model})
			return nil, ErrThrottled
		}
	}
	if t.walletBudget != nil {
		wl, _ := t.walletEffectiveLoad(now)
		if frac(wl, t.walletBudget.Tokens) >= t.walletBudget.SoftThrottleAt {
			t.throttlesTotal.Add(1)
			t.appendAudit(AuditEvent{At: now, Kind: "throttle", Reason: "wallet_soft", Provider: provider, Model: model})
			return nil, ErrThrottled
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := &Admission{
		tree:      t,
		leaf:      leaf,
		provider:  provider,
		chain:     chain,
		model:     model,
		tier:      tier,
		startedAt: now,
		ctx:       ctx,
		cancel:    cancel,
	}
	// Place the reservation on every node in the chain so it is visible to
	// concurrent admissions immediately. Drawn down by attribute() as real
	// tokens arrive; any remainder released in Release().
	if attribReserve > 0 {
		a.reservation = attribReserve
		a.reservedLeft.Store(attribReserve)
		for _, anc := range chain {
			anc.mu.Lock()
			anc.reserved += attribReserve
			anc.mu.Unlock()
		}
		// Mirror the per-node reservation at the wallet layer so the wallet
		// admission gate (walletEffectiveLoad) sees pending in-flight spend;
		// without it N concurrent agents across generous leaves all pass the
		// wallet gate at walletConsumed≈0 and overshoot the org cap unboundedly
		// (fix-wallet-admit-gate-has-no-in-flight-reservation).
		if t.walletBudget != nil {
			t.mu.Lock()
			t.walletReserved += attribReserve
			t.mu.Unlock()
		}
		// Place the matching reservation on the resolved tier so a concurrent
		// Opus swarm cannot collectively overshoot the tier ceiling before its
		// tokens are credited (feat_model_tier_override).
		if tier != nil && tier.budget > 0 {
			a.tierReservedLeft.Store(attribReserve)
			tier.mu.Lock()
			tier.reserved += attribReserve
			tier.mu.Unlock()
		}
	}
	leaf.mu.Lock()
	leaf.inFlight[a] = struct{}{}
	leaf.mu.Unlock()
	t.mu.Lock()
	t.inFlightCount++
	t.mu.Unlock()
	t.appendAudit(AuditEvent{At: now, Kind: "admit", Group: leaf.path, Provider: provider, Model: model})
	return a, nil
}

// chainToRoot returns [leaf, parent, ..., root].
func chainToRoot(n *node) []*node {
	out := make([]*node, 0, 6)
	for cur := n; cur != nil; cur = cur.parent {
		out = append(out, cur)
	}
	return out
}

// GroupPath returns the dotted leaf path for this admission.
func (a *Admission) GroupPath() string { return a.leaf.path }

// GroupForKey resolves an inbound api key to the dotted leaf path it is bound
// to, or "" when no leaf claims it. The proxy uses it to label a rejection with
// the bucket the request belonged to (X-TokenCtl-Group on the deny path), which
// Admit cannot supply because it returns no ticket on the error path
// (fix-deny-response-missing-group-header).
func (t *Tree) GroupForKey(apiKey string) string {
	if leaf, ok := t.leafByKey[apiKey]; ok {
		return leaf.path
	}
	return ""
}

// AddInput credits n input tokens to the leaf and every ancestor, updates
// the wallet (if configured) and the per-provider total.
func (a *Admission) AddInput(n int64) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	a.in += n
	a.mu.Unlock()
	a.tree.attribute(a, n)
}

// AddOutput is the symmetric counterpart of AddInput.
func (a *Admission) AddOutput(n int64) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	a.out += n
	a.mu.Unlock()
	a.tree.attribute(a, n)
}

// Release returns the in-flight slot. Idempotent; safe in defer.
func (a *Admission) Release() {
	if !a.released.CompareAndSwap(false, true) {
		return
	}
	// Release any reservation the request didn't burn through so phantom
	// in-flight load doesn't pin the tree (fix-admit-check-then-act-overshoot).
	a.releaseReservation()
	a.leaf.mu.Lock()
	delete(a.leaf.inFlight, a)
	a.leaf.mu.Unlock()
	a.tree.mu.Lock()
	a.tree.inFlightCount--
	a.tree.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
	a.tree.appendAudit(AuditEvent{
		At:        time.Now(),
		Kind:      "release",
		Group:     a.leaf.path,
		Provider:  a.provider,
		Model:     a.model,
		InTokens:  a.in,
		OutTokens: a.out,
	})
}

// drawReservation removes up to n from the still-held reservation and returns
// the amount actually drawn. Used by attribute() to keep consumed+reserved
// conserved as real tokens replace the estimate.
func (a *Admission) drawReservation(n int64) int64 {
	for {
		cur := a.reservedLeft.Load()
		if cur <= 0 {
			return 0
		}
		draw := n
		if draw > cur {
			draw = cur
		}
		if a.reservedLeft.CompareAndSwap(cur, cur-draw) {
			return draw
		}
	}
}

// releaseReservation removes whatever reservation is still held from every
// node on the chain. Called from Release() so a request that under-ran its
// estimate (or never reported usage) doesn't leave phantom load pinned on the
// tree (fix-admit-check-then-act-overshoot).
func (a *Admission) releaseReservation() {
	left := a.reservedLeft.Swap(0)
	if left <= 0 {
		return
	}
	for _, anc := range a.chain {
		anc.mu.Lock()
		anc.reserved -= left
		if anc.reserved < 0 {
			anc.reserved = 0
		}
		anc.mu.Unlock()
	}
	// Drain the matching reservation from the org wallet so a released
	// request doesn't leave phantom in-flight load pinned against the wallet
	// cap (fix-wallet-admit-gate-has-no-in-flight-reservation). The floor
	// keeps walletReserved >= 0 across every admit path (deny / throttle /
	// normal release); the walletBudget guard avoids touching the counter on
	// trees without a wallet.
	t := a.tree
	t.mu.Lock()
	if t.walletBudget != nil {
		t.walletReserved -= left
		if t.walletReserved < 0 {
			t.walletReserved = 0
		}
	}
	t.mu.Unlock()
	// Drain the matching reservation from the resolved tier so a released
	// request doesn't leave phantom in-flight load pinned against the tier
	// ceiling (feat_model_tier_override).
	if a.tier != nil && a.tier.budget > 0 {
		tleft := a.tierReservedLeft.Swap(0)
		if tleft > 0 {
			a.tier.mu.Lock()
			a.tier.reserved -= tleft
			if a.tier.reserved < 0 {
				a.tier.reserved = 0
			}
			a.tier.mu.Unlock()
		}
	}
}

// Context returns a context that is cancelled when the request is preempted
// by the arbiter or released by the proxy. Proxy m3 wiring will pass this as
// the upstream HTTP context so cancellation tears down the upstream connection.
func (a *Admission) Context() context.Context { return a.ctx }

// Preempted reports whether this admission was cancelled by the arbiter.
func (a *Admission) Preempted() bool { return a.preempted.Load() }

// attribute walks the chain and credits n tokens to each ancestor, the
// wallet, and the per-provider counter. It also persists best-effort.
//
// A single now is captured up front so every node + the wallet + the tier
// that rolls over on this delta does so against the *same* instant
// (fix-uncoordinated-window-reset-breaks-rollup) — a parent and child can no
// longer drift their windowStart across a boundary and break the
// sum(child.consumed) <= parent.consumed invariant.
//
// As real tokens are credited they draw down the per-request reservation held
// at admission (fix-admit-check-then-act-overshoot) so a node's effective
// load (consumed + reserved - carry) is conserved across the credit, never
// double-counting and never momentarily dipping below the true in-flight
// estimate.
//
// When the admission carries a model tier (feat_model_tier_override) the raw
// delta is scaled by the tier's cost_multiplier so Opus-class spend counts
// proportionate to its per-token cost, and the scaled delta is credited to the
// tier's own windowed counter (drawn down against the tier reservation the
// same way node reservations are).
func (t *Tree) attribute(a *Admission, rawN int64) {
	now := time.Now()
	// Apply the tier cost multiplier to the attributed delta so an Opus token
	// (~10x Haiku) consumes ~10x the budget headroom. The reservation system
	// holds reserves in the same attributed-token units, so the draw + credit
	// stay conserved.
	n := rawN
	if a.tier != nil && a.tier.costMult != 1.0 {
		scaled := int64(math.Round(float64(rawN) * a.tier.costMult))
		if scaled > 0 {
			n = scaled
		}
	}
	// Draw down the reservation by the amount we're about to credit, bounded
	// by what's still held. The drawn amount is removed from each node's
	// reserved counter so reserved + consumed stays monotone w.r.t. real spend.
	draw := a.drawReservation(n)
	for _, anc := range a.chain {
		anc.mu.Lock()
		anc.maybeRolloverLocked(now)
		anc.consumed += n
		if draw > 0 {
			anc.reserved -= draw
			if anc.reserved < 0 {
				anc.reserved = 0
			}
		}
		c, ws := anc.consumed, anc.windowStart
		anc.mu.Unlock()
		if t.state != nil {
			_ = t.state.SaveCounter(anc.path, c, ws)
		}
	}
	t.mu.Lock()
	if t.walletBudget != nil {
		if t.walletWindowD > 0 && now.Sub(t.walletWindowStart) >= t.walletWindowD {
			t.walletConsumed = 0
			t.walletWindowStart = now
			// Per-provider totals must roll over with the wallet, otherwise
			// sum(providerConsumed) > walletConsumed forever after the first
			// boundary and walletGuard preempts a stale window-1 heavy hitter
			// instead of the current window's
			// (fix-providerconsumed-not-reset-on-wallet-window-rollover).
			t.providerConsumed = map[string]int64{}
		}
		t.walletConsumed += n
		if draw > 0 {
			// Draw down the wallet reservation by the same amount just
			// credited, keeping walletConsumed + walletReserved conserved as
			// real tokens replace the in-flight estimate
			// (fix-wallet-admit-gate-has-no-in-flight-reservation).
			t.walletReserved -= draw
			if t.walletReserved < 0 {
				t.walletReserved = 0
			}
		}
		wc, wws := t.walletConsumed, t.walletWindowStart
		t.providerConsumed[a.provider] += n
		t.mu.Unlock()
		// Persist the org wallet on every attribution, not only on graceful
		// Close (fix-wallet-counter-not-persisted-on-attribution): a crash /
		// SIGKILL / OOM between windows otherwise loses the whole window's
		// org-level spend and SetWallet reloads it as 0, silently resetting
		// the hard org cap.
		if t.state != nil {
			_ = t.state.SaveCounter("__wallet__", wc, wws)
		}
	} else {
		t.providerConsumed[a.provider] += n
		t.mu.Unlock()
	}
	// Credit the resolved tier's windowed counter and draw down its in-flight
	// reservation (feat_model_tier_override). The tier counter is independent
	// of the node chain so an Opus swarm is hard-capped at the tier ceiling
	// even when the parent budget has room.
	if a.tier != nil {
		ts := a.tier
		ts.mu.Lock()
		ts.maybeRolloverLocked(now)
		ts.consumed += n
		if tdraw := a.drawTierReservation(n); tdraw > 0 {
			ts.reserved -= tdraw
			if ts.reserved < 0 {
				ts.reserved = 0
			}
		}
		c, ws := ts.consumed, ts.windowStart
		ts.mu.Unlock()
		// Persist the per-tier windowed counter on every attribution, not only
		// on graceful Close, so a crash / SIGKILL / OOM between windows cannot
		// zero the tier hard cap mid-window (the node + wallet paths already
		// persist above). Without this the per-tier hard sub-ceiling was the
		// ONLY budget counter not durable across restarts
		// (fix-tier-counter-not-persisted-across-restart).
		if t.state != nil {
			_ = t.state.SaveCounter(tierCounterKey(ts.name), c, ws)
		}
	}
}

// drawTierReservation removes up to n from the still-held tier reservation and
// returns the amount actually drawn. Used by attribute() to keep the tier
// consumed + reserved conserved as real tokens replace the estimate
// (feat_model_tier_override). No-op when the admission's tier had no
// sub-ceiling (tierReservedLeft stays 0).
func (a *Admission) drawTierReservation(n int64) int64 {
	for {
		cur := a.tierReservedLeft.Load()
		if cur <= 0 {
			return 0
		}
		draw := n
		if draw > cur {
			draw = cur
		}
		if a.tierReservedLeft.CompareAndSwap(cur, cur-draw) {
			return draw
		}
	}
}

// ---------------------------------------------------------------------------
// Snapshot for /v1/snapshot (consumed by `tokenctl top`)
// ---------------------------------------------------------------------------

// Snapshot returns a JSON-ready view matching cmd/tokenctl's topSnapshot
// shape. Fields named here are stable; callers MAY ignore unknown fields.
func (t *Tree) Snapshot() any {
	out := struct {
		GeneratedAt time.Time `json:"generated_at"`
		Wallet      *struct {
			BudgetTokens   int64   `json:"budget_tokens"`
			ConsumedTokens int64   `json:"consumed_tokens"`
			Frac           float64 `json:"frac_used"`
		} `json:"wallet,omitempty"`
		Groups []struct {
			Path           string  `json:"path"`
			Weight         int     `json:"weight"`
			Window         string  `json:"window"`
			BudgetTokens   int64   `json:"budget_tokens"`
			ConsumedTokens int64   `json:"consumed_tokens"`
			InFlight       int     `json:"in_flight"`
			State          string  `json:"state"`
			Frac           float64 `json:"frac_used"`
		} `json:"groups"`
		InFlight  int   `json:"in_flight"`
		Denies    int64 `json:"denies_total"`
		Throttles int64 `json:"throttles_total"`
		Preempts  int64 `json:"preempts_total"`
		Providers []struct {
			Name           string `json:"name"`
			ConsumedTokens int64  `json:"consumed_tokens"`
		} `json:"providers,omitempty"`
		Tiers []TierStat `json:"tiers,omitempty"`
	}{GeneratedAt: time.Now()}

	for _, n := range t.flat {
		c, _ := n.snapshotConsumed()
		var (
			budget int64
			window string
			state  = "ok"
			fr     float64
		)
		if n.budget != nil {
			budget = n.budget.Tokens
			window = n.budget.Window
			fr = frac(c, budget)
			switch {
			case fr >= 1.0:
				state = "hard"
			case fr >= n.budget.SoftThrottleAt:
				state = "soft"
			}
		}
		n.mu.Lock()
		inflight := len(n.inFlight)
		n.mu.Unlock()
		out.Groups = append(out.Groups, struct {
			Path           string  `json:"path"`
			Weight         int     `json:"weight"`
			Window         string  `json:"window"`
			BudgetTokens   int64   `json:"budget_tokens"`
			ConsumedTokens int64   `json:"consumed_tokens"`
			InFlight       int     `json:"in_flight"`
			State          string  `json:"state"`
			Frac           float64 `json:"frac_used"`
		}{n.path, n.weight, window, budget, c, inflight, state, fr})
	}

	if t.walletBudget != nil {
		wc, _ := t.walletSnapshot()
		out.Wallet = &struct {
			BudgetTokens   int64   `json:"budget_tokens"`
			ConsumedTokens int64   `json:"consumed_tokens"`
			Frac           float64 `json:"frac_used"`
		}{t.walletBudget.Tokens, wc, frac(wc, t.walletBudget.Tokens)}
	}

	t.mu.Lock()
	out.InFlight = int(t.inFlightCount)
	keys := make([]string, 0, len(t.providerConsumed))
	for k := range t.providerConsumed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.Providers = append(out.Providers, struct {
			Name           string `json:"name"`
			ConsumedTokens int64  `json:"consumed_tokens"`
		}{k, t.providerConsumed[k]})
	}
	t.mu.Unlock()
	out.Denies = t.deniesTotal.Load()
	out.Throttles = t.throttlesTotal.Load()
	out.Preempts = t.preemptsTotal.Load()
	if stats := t.TierStats(); len(stats) > 0 {
		out.Tiers = stats
	}
	return out
}

// ---------------------------------------------------------------------------
// Prometheus collector
// ---------------------------------------------------------------------------

func (t *Tree) initPromDescs() {
	t.descConsumed = prometheus.NewDesc(
		"tokenctl_group_consumed_tokens",
		"Tokens consumed in the current window per tree node.",
		[]string{"group"}, nil,
	)
	t.descBudget = prometheus.NewDesc(
		"tokenctl_group_budget_tokens",
		"Configured token ceiling per tree node.",
		[]string{"group"}, nil,
	)
	t.descInFlight = prometheus.NewDesc(
		"tokenctl_group_in_flight",
		"In-flight admissions held by each leaf.",
		[]string{"group"}, nil,
	)
	t.descWallet = prometheus.NewDesc(
		"tokenctl_wallet_consumed_tokens",
		"Tokens consumed against the org-level wallet ceiling.",
		nil, nil,
	)
	t.descDenies = prometheus.NewDesc(
		"tokenctl_denies_total",
		"Total hard denies issued (sum across groups + wallet).",
		nil, nil,
	)
	t.descThrottle = prometheus.NewDesc(
		"tokenctl_throttles_total",
		"Total soft-throttle responses issued.",
		nil, nil,
	)
	t.descPreempts = prometheus.NewDesc(
		"tokenctl_preempts_total",
		"Total admissions cancelled by the arbiter.",
		nil, nil,
	)
	t.descAuditFailures = prometheus.NewDesc(
		"tokenctl_audit_write_failures_total",
		"Total audit events lost to an AppendAudit write-transaction failure (disk-full, transient bbolt error, closed DB).",
		nil, nil,
	)
}

// Describe implements prometheus.Collector.
func (t *Tree) Describe(ch chan<- *prometheus.Desc) {
	ch <- t.descConsumed
	ch <- t.descBudget
	ch <- t.descInFlight
	ch <- t.descWallet
	ch <- t.descDenies
	ch <- t.descThrottle
	ch <- t.descPreempts
	ch <- t.descAuditFailures
}

// Collect implements prometheus.Collector by walking the current tree state.
// Using a custom collector keeps the gauge values authoritative (no drift
// vs the snapshot endpoint).
func (t *Tree) Collect(ch chan<- prometheus.Metric) {
	for _, n := range t.flat {
		c, _ := n.snapshotConsumed()
		ch <- prometheus.MustNewConstMetric(t.descConsumed, prometheus.GaugeValue, float64(c), n.path)
		if n.budget != nil {
			ch <- prometheus.MustNewConstMetric(t.descBudget, prometheus.GaugeValue, float64(n.budget.Tokens), n.path)
		}
		n.mu.Lock()
		ch <- prometheus.MustNewConstMetric(t.descInFlight, prometheus.GaugeValue, float64(len(n.inFlight)), n.path)
		n.mu.Unlock()
	}
	if t.walletBudget != nil {
		wc, _ := t.walletSnapshot()
		ch <- prometheus.MustNewConstMetric(t.descWallet, prometheus.GaugeValue, float64(wc))
	}
	ch <- prometheus.MustNewConstMetric(t.descDenies, prometheus.CounterValue, float64(t.deniesTotal.Load()))
	ch <- prometheus.MustNewConstMetric(t.descThrottle, prometheus.CounterValue, float64(t.throttlesTotal.Load()))
	ch <- prometheus.MustNewConstMetric(t.descPreempts, prometheus.CounterValue, float64(t.preemptsTotal.Load()))
	ch <- prometheus.MustNewConstMetric(t.descAuditFailures, prometheus.CounterValue, float64(t.auditWriteFailures.Load()))
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// snapshotConsumed returns (consumed, windowStart) for a node, applying a
// lazy window reset so callers always see a fresh-relative value.
func (n *node) snapshotConsumed() (int64, time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.maybeRolloverLocked(time.Now())
	return n.consumed, n.windowStart
}

// effectiveLoad returns consumed + reserved - carry (the in-flight estimate held
// by live admissions minus the rolled-over headroom bump) for a node, applying
// a lazy window reset against now. This is the value the admission gate
// compares against budgets so a concurrent swarm that has admitted but not yet
// been credited still counts toward the ceiling (fix-admit-check-then-act-
// overshoot). The carry offset (feat_budget_reset_policy) lets a node spend its
// rolled-over headroom before the window's ceiling bites.
func (n *node) effectiveLoad(now time.Time) (int64, time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.maybeRolloverLocked(now)
	load := n.consumed + n.reserved - n.carry
	if load < 0 {
		load = 0
	}
	return load, n.windowStart
}

// maybeRolloverLocked resets the node's window against the supplied now if the
// window has elapsed. The caller MUST hold n.mu. Passing a single now down a
// whole chain (see attribute / Tree.rolloverAll) is what keeps parent and child
// windowStart coherent across a boundary (fix-uncoordinated-window-reset-
// breaks-rollup). Reservations are NOT zeroed on rollover — an in-flight
// request that straddles a window boundary still holds real headroom in the new
// window.
//
// feat_budget_reset_policy: the rollover policy is per-node.
//   - hard (default, today's behaviour): consumed is zeroed.
//   - rollover {rollover_cap_pct: N}: min(unspent_ceiling, N% of ceiling) is
//     carried into the next window as a transient headroom bump (n.carry),
//     consumed first and released after one window (not re-baselined into the
//     next window's ceiling). The carry is recomputed from THIS window's true
//     ceiling usage (consumed minus the prior carry) so an unused carry does
//     not leak forward.
//   - grace {grace_period: Xm}: the old window's ceiling stays live for Xm
//     past rollover before the reset fires.
func (n *node) maybeRolloverLocked(now time.Time) {
	if n.windowD <= 0 || now.Sub(n.windowStart) < n.windowD {
		return
	}
	// grace: keep the old window's ceiling live for graceD past the nominal
	// rollover instant before flipping (feat_budget_reset_policy).
	if n.resetPolicy != nil && n.resetPolicy.Mode == "grace" && n.graceD > 0 {
		if now.Sub(n.windowStart) < n.windowD+n.graceD {
			return
		}
	}
	// Compute the carry into the NEXT window from THIS window's unspent
	// ceiling (rollover policy). trueUsed excludes the prior carry so an
	// unused carry does not leak forward as ceiling unspent.
	var newCarry int64
	if n.budget != nil && n.resetPolicy != nil && n.resetPolicy.Mode == "rollover" && n.resetPolicy.RolloverCapPct > 0 {
		trueUsed := n.consumed - n.carry
		if trueUsed < 0 {
			trueUsed = 0
		}
		if unspent := n.budget.Tokens - trueUsed; unspent > 0 {
			cap := int64(math.Round(float64(n.budget.Tokens) * n.resetPolicy.RolloverCapPct / 100))
			if unspent < cap {
				cap = unspent
			}
			newCarry = cap
		}
	}
	n.carry = newCarry
	n.consumed = 0
	n.windowStart = now
}

func (n *node) bumpDenies() {
	n.mu.Lock()
	n.denies++
	n.mu.Unlock()
}

func (n *node) bumpThrottles() {
	n.mu.Lock()
	n.throttles++
	n.mu.Unlock()
}

// rolloverAll resets every node + the wallet whose window has elapsed against
// a single now. Driven by the arbiter tick so the whole tree rolls coherently
// — the documented sum(child.consumed) <= parent.consumed invariant holds
// across a window boundary instead of drifting per-node
// (fix-uncoordinated-window-reset-breaks-rollup). Lazy resets in the read /
// attribute paths remain as a fallback for when the arbiter is stopped, but
// they too now reset whole chains against one now.
func (t *Tree) rolloverAll(now time.Time) {
	for _, n := range t.flat {
		n.mu.Lock()
		n.maybeRolloverLocked(now)
		n.mu.Unlock()
	}
	t.mu.Lock()
	if t.walletBudget != nil && t.walletWindowD > 0 && now.Sub(t.walletWindowStart) >= t.walletWindowD {
		t.walletConsumed = 0
		t.walletWindowStart = now
		// Reset per-provider totals with the wallet window so they stay
		// coherent with walletConsumed — walletGuard targets the current
		// window's heavy hitter, not a stale lifetime total
		// (fix-providerconsumed-not-reset-on-wallet-window-rollover).
		t.providerConsumed = map[string]int64{}
		if t.state != nil {
			c, ws := t.walletConsumed, t.walletWindowStart
			t.mu.Unlock()
			_ = t.state.SaveCounter("__wallet__", c, ws)
			return
		}
	}
	t.mu.Unlock()
}

// walletEffectiveLoad returns walletConsumed + walletReserved — the in-flight
// estimate held by live admissions — for the org wallet, applying a lazy window
// reset against now. This is the value the wallet admission gate compares
// against the ceiling so a concurrent swarm that has admitted but not yet been
// credited cannot collectively overshoot the org cap
// (fix-wallet-admit-gate-has-no-in-flight-reservation): the wallet-layer
// analogue of node.effectiveLoad. walletReserved is intentionally NOT reset on
// rollover (an in-flight request straddling a boundary still holds real
// headroom, mirroring maybeRolloverLocked); per-provider totals ARE reset here
// so they stay coherent with the windowed walletConsumed
// (fix-providerconsumed-not-reset-on-wallet-window-rollover).
func (t *Tree) walletEffectiveLoad(now time.Time) (int64, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.walletWindowD > 0 && now.Sub(t.walletWindowStart) >= t.walletWindowD {
		t.walletConsumed = 0
		t.walletWindowStart = now
		t.providerConsumed = map[string]int64{}
	}
	load := t.walletConsumed + t.walletReserved
	if load < 0 {
		load = 0
	}
	return load, t.walletWindowStart
}

func (t *Tree) walletSnapshot() (int64, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.walletWindowD > 0 && time.Since(t.walletWindowStart) >= t.walletWindowD {
		t.walletConsumed = 0
		t.walletWindowStart = time.Now()
		// Per-provider totals roll over with the wallet window here too —
		// walletSnapshot is the lazy rollover path used by Snapshot / Collect
		// and walletGuard, so it must reset providers to stay coherent with
		// windowed walletConsumed (fix-providerconsumed-not-reset-on-wallet-
		// window-rollover).
		t.providerConsumed = map[string]int64{}
	}
	return t.walletConsumed, t.walletWindowStart
}

func frac(consumed, budget int64) float64 {
	if budget <= 0 {
		return 0
	}
	return float64(consumed) / float64(budget)
}

// appendAudit records a terminal admission-lifecycle event (admit / deny /
// throttle / preempt / release) via the state store. The store's AppendAudit
// is a synchronous bbolt write transaction (state.go:159-177) that can fail on
// disk-full, a transient bbolt error, or a closed DB. The store package's own
// doc-comment (state.go:17-18) warns that "losing one is a compliance hole,"
// so a failure here must NOT be silently swallowed: we log it (slog.Error with
// the event kind + group + error) and increment tokenctl_audit_write_failures
// so the operator has a signal that audit events are being dropped. We do NOT
// panic or block the admission hot path (the bbolt tx is already synchronous,
// so logging + an atomic add add no latency) — the event is dropped
// defensively, matching the asymmetry the already-fixed counter-flush path
// (state.go flush() re-queues on tx error) closes for counter writes
// (fix-audit-append-error-silently-swallowed).
func (t *Tree) appendAudit(e AuditEvent) {
	if t.state == nil {
		return
	}
	if err := t.state.AppendAudit(e); err != nil {
		t.auditWriteFailures.Add(1)
		if t.log != nil {
			t.log.Error("audit append failed",
				"kind", e.Kind,
				"group", e.Group,
				"provider", e.Provider,
				"model", e.Model,
				"err", err)
		}
	}
}

// debugString is a compact dump of the tree, useful only for tests / dev.
// Exported via String() so callers can `%v` a *Tree in logs.
func (t *Tree) String() string {
	var b strings.Builder
	t.printNode(&b, t.root, 0)
	return b.String()
}

func (t *Tree) printNode(b *strings.Builder, n *node, depth int) {
	if n == nil {
		return
	}
	indent := strings.Repeat("  ", depth)
	c, _ := n.snapshotConsumed()
	var budget int64
	if n.budget != nil {
		budget = n.budget.Tokens
	}
	fmt.Fprintf(b, "%s- %s (weight=%d consumed=%d budget=%d)\n",
		indent, n.path, n.weight, c, budget)
	for _, child := range n.children {
		t.printNode(b, child, depth+1)
	}
}
