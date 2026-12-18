package tsextractor

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/enola-labs/enola/internal/facts"
)

func TestExtract_SameDirectoryImportsHaveDistinctDependencyFactIdentities(t *testing.T) {
	const (
		surfaceFile  = "apps/mobile-v2/src/appSurfaces/firstSessionAppSurface.tsx"
		surfaceDir   = "apps/mobile-v2/src/appSurfaces"
		targetDir    = "apps/mobile-v2/src/screens/onboarding-first-session"
		screenFile   = targetDir + "/OnboardingFirstSessionScreen.tsx"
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

	files := map[string]string{
		surfaceFile: `
import { useState } from 'react';
import { DeepScan56ScreenContent } from '../screens/onboarding-first-session/DeepScan56Screen';
import { OnboardingFirstSessionScreenContent } from '../screens/onboarding-first-session/OnboardingFirstSessionScreen';
import { NEUTRAL_POSTFLOW_RECAP_FIXTURE } from '../screens/onboarding-first-session/onboardingLockedStateTruth';
import { OnboardingScreenAppear } from '../screens/onboarding-first-session/OnboardingScreenAppear';
import { onboardingScreenAppearKey } from '../screens/onboarding-first-session/onboardingScreenAppearKey';
import { PreparingProfileScreenContent } from '../screens/onboarding-first-session/PreparingProfileScreen';
import { RiskIntroScreenContent } from '../screens/onboarding-first-session/RiskIntroScreen';
import { RiskUnknownNewMemberScreenContent } from '../screens/onboarding-first-session/RiskUnknownNewMemberScreen';
import type { OnboardingFirstSessionScreenProps } from '../screens/onboarding-first-session/types';
import { missingHelper } from '../screens/onboarding-first-session/doesNotExist';

export function FirstSessionScreenComposer(props: OnboardingFirstSessionScreenProps) {
  return [
    useState,
    DeepScan56ScreenContent,
    OnboardingFirstSessionScreenContent,
    NEUTRAL_POSTFLOW_RECAP_FIXTURE,
    OnboardingScreenAppear,
    onboardingScreenAppearKey,
    PreparingProfileScreenContent,
    RiskIntroScreenContent,
    RiskUnknownNewMemberScreenContent,
    missingHelper,
    props,
  ];
}
`,
		targetDir + "/DeepScan56Screen.tsx":              `export function DeepScan56ScreenContent() { return null; }`,
		targetDir + "/OnboardingFirstSessionScreen.tsx": `
import { NEUTRAL_POSTFLOW_RECAP_FIXTURE } from './onboardingLockedStateTruth';
import { OnboardingScreenAppear } from './OnboardingScreenAppear';
import { onboardingScreenAppearKey } from './onboardingScreenAppearKey';
import type { OnboardingFirstSessionScreenProps } from './types';

export function OnboardingFirstSessionScreenContent(props: OnboardingFirstSessionScreenProps) {
  return [NEUTRAL_POSTFLOW_RECAP_FIXTURE, OnboardingScreenAppear, onboardingScreenAppearKey, props];
}
`,
		targetDir + "/onboardingLockedStateTruth.ts":     `export const NEUTRAL_POSTFLOW_RECAP_FIXTURE = 1;`,
		targetDir + "/OnboardingScreenAppear.tsx":        `export function OnboardingScreenAppear() { return null; }`,
		targetDir + "/onboardingScreenAppearKey.ts":      `export function onboardingScreenAppearKey() { return 'k'; }`,
		targetDir + "/PreparingProfileScreen.tsx":        `export function PreparingProfileScreenContent() { return null; }`,
		targetDir + "/RiskIntroScreen.tsx":               `export function RiskIntroScreenContent() { return null; }`,
		targetDir + "/RiskUnknownNewMemberScreen.tsx":    `export function RiskUnknownNewMemberScreenContent() { return null; }`,
		targetDir + "/types.ts":                          `export type OnboardingFirstSessionScreenProps = { stateId: string };`,
	}

	ff := extractAll(t, files, false)

	gotSurfaceIDs := map[string]string{}
	gotSurfaceNames := map[string]bool{}
	gotSurfaceTargets := map[string]bool{}
	var externalFact, unresolvedFact *facts.Fact
	for i := range ff {
		f := &ff[i]
		if f.Kind != facts.KindDependency || f.File != surfaceFile {
			continue
		}
		switch f.PropString("source") {
		case "external":
			externalFact = f
		case "internal":
			tf := f.PropString(facts.PropTargetFile)
			if tf == "" {
				unresolvedFact = f
				continue
			}
			if !hasRelation(*f, facts.RelImports, targetDir) {
				t.Fatalf("dependency %q missing RelImports -> %s: %+v", f.Name, targetDir, f.Relations)
			}
			wantName := surfaceDir + " -> " + tf
			if f.Name != wantName {
				t.Errorf("dependency Name = %q, want %q", f.Name, wantName)
			}
			id := f.Identity()
			if prev, dup := gotSurfaceIDs[id]; dup {
				t.Fatalf("FactID collision %s between %q and %q", id, prev, tf)
			}
			gotSurfaceIDs[id] = tf
			gotSurfaceNames[f.Name] = true
			gotSurfaceTargets[tf] = true
		}
	}

	if len(gotSurfaceIDs) != len(wantTargets) || len(gotSurfaceNames) != len(wantTargets) || len(gotSurfaceTargets) != len(wantTargets) {
		t.Fatalf("got %d ids, %d names, %d target_files; want %d\n%s",
			len(gotSurfaceIDs), len(gotSurfaceNames), len(gotSurfaceTargets), len(wantTargets), importDump(ff, surfaceFile))
	}
	for _, want := range wantTargets {
		if !gotSurfaceTargets[want] {
			t.Errorf("missing target_file %q", want)
		}
	}

	// Sibling imports inside OnboardingFirstSessionScreen.tsx must also stay distinct.
	wantSiblings := []string{
		targetDir + "/onboardingLockedStateTruth.ts",
		targetDir + "/OnboardingScreenAppear.tsx",
		targetDir + "/onboardingScreenAppearKey.ts",
		targetDir + "/types.ts",
	}
	gotSiblingIDs := map[string]string{}
	for _, f := range ff {
		if f.Kind != facts.KindDependency || f.File != screenFile || f.PropString("source") != "internal" {
			continue
		}
		tf := f.PropString(facts.PropTargetFile)
		if !hasRelation(f, facts.RelImports, targetDir) {
			t.Fatalf("sibling dependency %q missing RelImports -> %s", f.Name, targetDir)
		}
		if wantName := targetDir + " -> " + tf; f.Name != wantName {
			t.Errorf("sibling dependency Name = %q, want %q", f.Name, wantName)
		}
		id := f.Identity()
		if prev, dup := gotSiblingIDs[id]; dup {
			t.Fatalf("sibling FactID collision %s between %q and %q", id, prev, tf)
		}
		gotSiblingIDs[id] = tf
	}
	if len(gotSiblingIDs) != len(wantSiblings) {
		t.Fatalf("got %d distinct sibling dependency IDs, want %d\n%s", len(gotSiblingIDs), len(wantSiblings), importDump(ff, screenFile))
	}

	// External and unresolved imports keep unchanged `dir -> target` names and IDs.
	if externalFact == nil {
		t.Fatal("missing external dependency for react")
	}
	if want := surfaceDir + " -> react"; externalFact.Name != want {
		t.Errorf("external Name = %q, want %q", externalFact.Name, want)
	}
	if got, want := externalFact.Identity(), facts.FactID(externalFact.Repo, facts.KindDependency, surfaceDir+" -> react", surfaceFile); got != want {
		t.Errorf("external FactID = %s, want %s", got, want)
	}
	if unresolvedFact == nil {
		t.Fatal("missing unresolved internal dependency for doesNotExist")
	}
	wantUnresolved := surfaceDir + " -> " + targetDir + "/doesNotExist"
	if unresolvedFact.Name != wantUnresolved {
		t.Errorf("unresolved Name = %q, want %q", unresolvedFact.Name, wantUnresolved)
	}
	if got, want := unresolvedFact.Identity(), facts.FactID(unresolvedFact.Repo, facts.KindDependency, wantUnresolved, surfaceFile); got != want {
		t.Errorf("unresolved FactID = %s, want %s", got, want)
	}

	// store.WriteJSONL must emit 9 distinct `id` values with resolved `target_id`s.
	s := facts.NewStore()
	s.Add(ff...)
	var buf bytes.Buffer
	if err := s.WriteJSONL(&buf); err != nil {
		t.Fatal(err)
	}
	jsonlIDs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["kind"] != facts.KindDependency || row["file"] != surfaceFile {
			continue
		}
		props, _ := row["props"].(map[string]any)
		tf, _ := props[facts.PropTargetFile].(string)
		if tf == "" {
			continue
		}
		id, _ := row["id"].(string)
		if id == "" {
			t.Fatalf("JSONL row missing id: %v", row)
		}
		if prev, dup := jsonlIDs[id]; dup {
			t.Fatalf("JSONL id collision %s between %q and %q", id, prev, tf)
		}
		rels, _ := row["relations"].([]any)
		resolved := false
		for _, raw := range rels {
			rel, _ := raw.(map[string]any)
			if rel["kind"] == facts.RelImports && rel["target"] == targetDir {
				if tid, _ := rel["target_id"].(string); tid != "" {
					resolved = true
				}
			}
		}
		if !resolved {
			t.Errorf("JSONL dependency for %s missing resolved target_id to %s: %v", tf, targetDir, rels)
		}
		jsonlIDs[id] = tf
	}
	if len(jsonlIDs) != len(wantTargets) {
		t.Fatalf("JSONL emitted %d resolved dependency ids for %s, want %d", len(jsonlIDs), surfaceFile, len(wantTargets))
	}
}

func TestExtract_ViteVersionedAndDuplicateSameFileImports(t *testing.T) {
	ff := extractAll(t, map[string]string{
		"src/a.ts": `export type A = { id: string }; export const b = 1;`,
		"src/bus.ts": `export const bus = 1;`,
		"src/dup.ts": `
import type { A } from './a';
import { b } from './a';
export const value = (x: A) => [x, b];
`,
		"src/vite.ts": `
import { bus as bus1 } from './bus?v=1';
import { bus as bus2 } from './bus?v=2';
export async function loadDynamic() {
  const d1 = await import('./bus?v=dyn1');
  const d2 = await import('./bus?v=dyn2');
  return [bus1, bus2, d1, d2];
}
`,
	}, false)

	// Duplicate static imports of the exact same target file still share one Fact.Identity().
	var dupFacts []facts.Fact
	for _, f := range ff {
		if f.Kind == facts.KindDependency && f.File == "src/dup.ts" && f.PropString(facts.PropTargetFile) == "src/a.ts" {
			dupFacts = append(dupFacts, f)
		}
	}
	if len(dupFacts) != 2 {
		t.Fatalf("expected 2 static dependency facts in src/dup.ts, got %d", len(dupFacts))
	}
	if dupFacts[0].Name != "src -> src/a.ts" || dupFacts[1].Name != "src -> src/a.ts" {
		t.Errorf("unexpected duplicate names: %q, %q", dupFacts[0].Name, dupFacts[1].Name)
	}
	if dupFacts[0].Identity() != dupFacts[1].Identity() {
		t.Errorf("duplicate static imports of src/a.ts should share one FactID, got %s vs %s", dupFacts[0].Identity(), dupFacts[1].Identity())
	}

	// Vite ?v= static and dynamic imports targeting the same file get distinct Fact.Name and Fact.Identity().
	wantViteNames := map[string]bool{
		"src -> src/bus.ts?v=1":    false,
		"src -> src/bus.ts?v=2":    false,
		"src -> src/bus.ts?v=dyn1": false,
		"src -> src/bus.ts?v=dyn2": false,
	}
	viteIDs := map[string]string{}
	for _, f := range ff {
		if f.Kind != facts.KindDependency || f.File != "src/vite.ts" {
			continue
		}
		if f.PropString(facts.PropTargetFile) != "src/bus.ts" {
			t.Errorf("vite dependency %q target_file = %q, want src/bus.ts", f.Name, f.PropString(facts.PropTargetFile))
		}
		if !hasRelation(f, facts.RelImports, "src") {
			t.Errorf("vite dependency %q missing RelImports -> src", f.Name)
		}
		if _, ok := wantViteNames[f.Name]; !ok {
			t.Fatalf("unexpected vite dependency name %q", f.Name)
		}
		wantViteNames[f.Name] = true
		id := f.Identity()
		if prev, dup := viteIDs[id]; dup {
			t.Fatalf("vite FactID collision %s between %q and %q", id, prev, f.Name)
		}
		viteIDs[id] = f.Name
	}
	for name, seen := range wantViteNames {
		if !seen {
			t.Errorf("missing vite dependency %q\n%s", name, importDump(ff, "src/vite.ts"))
		}
	}
}

func TestExtract_FrameworkImportIdentityUnchanged(t *testing.T) {
	ff := extractAll(t, map[string]string{
		"package.json":          `{"dependencies":{"@sveltejs/kit":"^2.0.0"}}`,
		"svelte.config.js":      `export default {};`,
		"src/routes/+page.ts":   `import { goto } from '$app/navigation'; export const go = goto;`,
	}, false)
	for _, f := range ff {
		if f.Kind == facts.KindDependency && f.File == "src/routes/+page.ts" {
			wantName := "src/routes -> $app/navigation"
			if f.Name != wantName {
				t.Fatalf("framework import Name = %q, want %q", f.Name, wantName)
			}
			if got, want := f.Identity(), facts.FactID(f.Repo, facts.KindDependency, wantName, "src/routes/+page.ts"); got != want {
				t.Fatalf("framework import FactID = %s, want %s", got, want)
			}
			return
		}
	}
	t.Fatal("missing SvelteKit framework dependency fact")
}
