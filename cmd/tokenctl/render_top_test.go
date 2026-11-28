package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestRenderTop_ShowsPreemptCount is the regression for
// fix-tokenctl-top-drops-preempt-count. The proxy's Tree.Snapshot() emits
// `preempts_total` (and the Prometheus collector exposes it), but the CLI-side
// topSnapshot struct had no matching field and renderTop's header printed only
// throttles + denies — so m3 arbiter preemptions (the plan's headline, shown in
// the demo asciinema) were invisible in the `tokenctl top` live view.
//
// This test decodes a snapshot JSON carrying preempts_total (proving the wire
// tag round-trips into the CLI struct) and asserts renderTop's header surfaces
// the preempt count. Against the pre-fix code it FAILS twice: the json field is
// dropped on decode (snap.Preempts stays 0) AND the header format has no
// preempts token at all.
func TestRenderTop_ShowsPreemptCount(t *testing.T) {
	// A realistic /v1/snapshot body: the server side (internal/budget) serialises
	// preempts_total alongside throttles_total / denies_total.
	raw := []byte(`{
		"generated_at": "2026-06-05T03:42:11Z",
		"groups": [
			{"path": "acme.team-platform.alice", "weight": 50, "window": "24h",
			 "budget_tokens": 5000000, "consumed_tokens": 4200, "in_flight": 1,
			 "state": "ok", "frac_used": 0.0}
		],
		"in_flight": 1,
		"denies_total": 2,
		"throttles_total": 5,
		"preempts_total": 3
	}`)

	var snap topSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	// The preempts_total field must land in the CLI struct — the pre-fix struct
	// had no such field, so this stayed 0 and the count was silently lost.
	if snap.Preempts != 3 {
		t.Fatalf("snap.Preempts = %d, want 3 (preempts_total dropped on decode)", snap.Preempts)
	}

	var buf bytes.Buffer
	renderTop(&buf, &snap)
	out := buf.String()

	if !strings.Contains(out, "preempts=3") {
		t.Errorf("renderTop header missing preempt count; want a %q token, got:\n%s", "preempts=3", out)
	}
	// The existing signals must remain present so we didn't regress the header.
	for _, want := range []string{"throttles=5", "denies=2", "in-flight=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("renderTop header missing %q, got:\n%s", want, out)
		}
	}
}

// TestRenderTop_ShowsModelTiers is the fix_top_drops_model_tier_counters
// regression. Tree.Snapshot emits `tiers` (budget.TierStat) and TierStat's
// doc-comment says it is "used by `tokenctl top`", but topSnapshot had no
// matching field and renderTop printed only the wallet, the groups and the
// per-provider totals. A tier sub-ceiling denies independently of every node
// budget, so the view could show every group "ok (0%)" while every request on
// that model was 429'd with X-TokenCtl-Reason: budget_exceeded_tier and nothing
// in `top` named the tier doing it.
//
// Against the pre-fix code this FAILS twice: the json field is dropped on decode
// (snap.Tiers stays empty) and the rendered output has no tier line at all.
func TestRenderTop_ShowsModelTiers(t *testing.T) {
	raw := []byte(`{
		"generated_at": "2026-11-28T18:00:00Z",
		"groups": [
			{"path": "acme.alice", "weight": 100, "window": "24h",
			 "budget_tokens": 500000, "consumed_tokens": 1200, "in_flight": 1,
			 "state": "ok", "frac_used": 0.0024}
		],
		"in_flight": 1,
		"denies_total": 4,
		"throttles_total": 0,
		"preempts_total": 0,
		"tiers": [
			{"name": "opus", "budget_tokens": 100000, "consumed_tokens": 100000, "in_flight": 2}
		]
	}`)

	var snap topSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if len(snap.Tiers) != 1 {
		t.Fatalf("snap.Tiers = %+v, want the single opus tier (tiers dropped on decode)", snap.Tiers)
	}
	if snap.Tiers[0].Name != "opus" || snap.Tiers[0].BudgetTokens != 100000 ||
		snap.Tiers[0].ConsumedTokens != 100000 || snap.Tiers[0].InFlight != 2 {
		t.Fatalf("snap.Tiers[0] = %+v, want opus/100000/100000/2", snap.Tiers[0])
	}

	var buf bytes.Buffer
	renderTop(&buf, &snap)
	out := buf.String()

	for _, want := range []string{"by model tier:", "opus", "100.0k / 100.0k = 100%", "in-flight=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("renderTop output missing %q for the model tier, got:\n%s", want, out)
		}
	}
	// The pre-existing sections must survive.
	for _, want := range []string{"acme.alice", "denies=4"} {
		if !strings.Contains(out, want) {
			t.Errorf("renderTop output missing %q, got:\n%s", want, out)
		}
	}
}

// TestRenderTop_OmitsTierSectionWithoutTiers pins the empty case: a tree with no
// model_tiers configured must render exactly the pre-existing view, with no
// dangling "by model tier:" heading.
func TestRenderTop_OmitsTierSectionWithoutTiers(t *testing.T) {
	snap := &topSnapshot{
		Groups: []topGroup{{Path: "acme.alice", Weight: 100, BudgetTokens: 500000}},
	}
	var buf bytes.Buffer
	renderTop(&buf, snap)
	if out := buf.String(); strings.Contains(out, "by model tier:") {
		t.Errorf("renderTop printed a tier section for a snapshot with no tiers:\n%s", out)
	}
}
