package graphsession

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/enola-labs/enola/internal/facts"
	"github.com/enola-labs/enola/internal/graphstream"
)

func TestSameDirectoryImportsEmitDistinctGraphStreamNodesAndResolvedEdges(t *testing.T) {
	const (
		surfaceFile = "apps/mobile-v2/src/appSurfaces/firstSessionAppSurface.tsx"
		surfaceDir  = "apps/mobile-v2/src/appSurfaces"
		targetDir   = "apps/mobile-v2/src/screens/onboarding-first-session"
		screenFile  = targetDir + "/OnboardingFirstSessionScreen.tsx"
	)
	wantTargets := []string{
		targetDir + "/DeepScan56Screen.tsx",
		targetDir + "/OnboardingFirstSessionScreen.tsx",
		targetDir + "/onboardingLockedStateTruth.ts",
		targetDir + "/OnboardingScreenAppear.tsx",
		targetDir + "/onboardingScreenAppearKey.ts",
		targetDir + "/PreparingProfileScreen.tsx",
		targetDir + "/RiskIntroScreen.tsx",
		targetDir + "/RiskUnknownNewMemberScreen.tsx",
		targetDir + "/types.ts",
	}

	dir := setupTSRepo(t, map[string]string{
		surfaceFile: `
import { DeepScan56ScreenContent } from '../screens/onboarding-first-session/DeepScan56Screen';
import { OnboardingFirstSessionScreenContent } from '../screens/onboarding-first-session/OnboardingFirstSessionScreen';
import { NEUTRAL_POSTFLOW_RECAP_FIXTURE } from '../screens/onboarding-first-session/onboardingLockedStateTruth';
import { OnboardingScreenAppear } from '../screens/onboarding-first-session/OnboardingScreenAppear';
import { onboardingScreenAppearKey } from '../screens/onboarding-first-session/onboardingScreenAppearKey';
import { PreparingProfileScreenContent } from '../screens/onboarding-first-session/PreparingProfileScreen';
import { RiskIntroScreenContent } from '../screens/onboarding-first-session/RiskIntroScreen';
import { RiskUnknownNewMemberScreenContent } from '../screens/onboarding-first-session/RiskUnknownNewMemberScreen';
import type { OnboardingFirstSessionScreenProps } from '../screens/onboarding-first-session/types';

export function FirstSessionScreenComposer(props: OnboardingFirstSessionScreenProps) {
  return [
    DeepScan56ScreenContent,
    OnboardingFirstSessionScreenContent,
    NEUTRAL_POSTFLOW_RECAP_FIXTURE,
    OnboardingScreenAppear,
    onboardingScreenAppearKey,
    PreparingProfileScreenContent,
    RiskIntroScreenContent,
    RiskUnknownNewMemberScreenContent,
    props,
  ];
}
`,
		targetDir + "/DeepScan56Screen.tsx": `export function DeepScan56ScreenContent() { return null; }`,
		screenFile: `
import { NEUTRAL_POSTFLOW_RECAP_FIXTURE } from './onboardingLockedStateTruth';
import { OnboardingScreenAppear } from './OnboardingScreenAppear';
import { onboardingScreenAppearKey } from './onboardingScreenAppearKey';
import type { OnboardingFirstSessionScreenProps } from './types';

export function OnboardingFirstSessionScreenContent(props: OnboardingFirstSessionScreenProps) {
  return [NEUTRAL_POSTFLOW_RECAP_FIXTURE, OnboardingScreenAppear, onboardingScreenAppearKey, props];
}
`,
		targetDir + "/onboardingLockedStateTruth.ts":  `export const NEUTRAL_POSTFLOW_RECAP_FIXTURE = 1;`,
		targetDir + "/OnboardingScreenAppear.tsx":     `export function OnboardingScreenAppear() { return null; }`,
		targetDir + "/onboardingScreenAppearKey.ts":   `export function onboardingScreenAppearKey() { return 'k'; }`,
		targetDir + "/PreparingProfileScreen.tsx":     `export function PreparingProfileScreenContent() { return null; }`,
		targetDir + "/RiskIntroScreen.tsx":            `export function RiskIntroScreenContent() { return null; }`,
		targetDir + "/RiskUnknownNewMemberScreen.tsx": `export function RiskUnknownNewMemberScreenContent() { return null; }`,
		targetDir + "/types.ts":                       `export type OnboardingFirstSessionScreenProps = { stateId: string };`,
	})

	eng := testEngine(t, dir)
	sink := &graphstream.MemorySink{}
	if _, err := Run(context.Background(), eng, dir, sink, Options{StateDir: filepath.Join(dir, ".enola", "graphstate")}); err != nil {
		t.Fatal(err)
	}
	c := applyGraph(t, sink)

	destMod, ok := moduleNode(c, targetDir)
	if !ok {
		t.Fatalf("missing KindModule node for %s", targetDir)
	}

	// Verify 9 distinct graphstream.Node IDs (all Occurrence: 0, no collision) on firstSessionAppSurface.tsx.
	depNodesByID := map[string]graphstream.Node{}
	depTargets := map[string]bool{}
	for _, n := range c.Owners[ownerKey(surfaceFile)] {
		if n.Kind != facts.KindDependency {
			continue
		}
		if n.Occurrence != 0 {
			t.Fatalf("unexpected dependency collision occurrence=%d on node %q (%s)", n.Occurrence, n.Name, n.ID)
		}
		tf, _ := n.Props[facts.PropTargetFile].(string)
		if tf == "" {
			continue
		}
		if wantName := surfaceDir + " -> " + tf; n.Name != wantName {
			t.Errorf("node Name = %q, want %q", n.Name, wantName)
		}
		if prev, dup := depNodesByID[n.ID]; dup {
			t.Fatalf("graphstream.Node ID collision %s between %q and %q", n.ID, prev.Name, n.Name)
		}
		depNodesByID[n.ID] = n
		depTargets[tf] = true
	}
	if len(depNodesByID) != len(wantTargets) {
		t.Fatalf("got %d distinct dependency nodes for %s, want %d", len(depNodesByID), surfaceFile, len(wantTargets))
	}
	for _, want := range wantTargets {
		if !depTargets[want] {
			t.Errorf("missing dependency node target_file %q", want)
		}
	}

	// Verify 9 resolved imports edges from those 9 distinct FromIDs targeting destMod.ID.
	edgeFromIDs := map[string]bool{}
	for _, e := range c.Edges[ownerKey(surfaceFile)] {
		if e.Kind != facts.RelImports {
			continue
		}
		if e.Resolution != graphstream.ResResolved || e.TargetID != destMod.ID || e.TargetName != targetDir {
			t.Fatalf("imports edge from %s got resolution=%s target=%q (%s), want resolved %q (%s)",
				e.FromID, e.Resolution, e.TargetName, e.TargetID, targetDir, destMod.ID)
		}
		if _, ok := depNodesByID[e.FromID]; !ok {
			t.Fatalf("imports edge FromID %s does not match any dependency node", e.FromID)
		}
		if edgeFromIDs[e.FromID] {
			t.Fatalf("duplicate imports edge FromID %s", e.FromID)
		}
		edgeFromIDs[e.FromID] = true
	}
	if len(edgeFromIDs) != len(wantTargets) {
		t.Fatalf("got %d resolved imports edges for %s, want %d", len(edgeFromIDs), surfaceFile, len(wantTargets))
	}

	// Verify sibling imports inside OnboardingFirstSessionScreen.tsx also emit 4 distinct Occurrence: 0 nodes.
	siblingIDs := map[string]bool{}
	for _, n := range c.Owners[ownerKey(screenFile)] {
		if n.Kind != facts.KindDependency {
			continue
		}
		if n.Occurrence != 0 {
			t.Fatalf("unexpected sibling dependency collision occurrence=%d on %q", n.Occurrence, n.Name)
		}
		siblingIDs[n.ID] = true
	}
	if len(siblingIDs) != 4 {
		t.Fatalf("got %d distinct sibling dependency nodes for %s, want 4", len(siblingIDs), screenFile)
	}
}
