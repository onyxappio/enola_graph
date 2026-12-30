package tsextractor

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/enola-labs/enola/internal/extractors/extcoverage"
	"github.com/enola-labs/enola/internal/extractors/tsutil"
	"io/fs"
	"log"
	"sync"

	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/enola-labs/enola/internal/clientspec"
	"github.com/enola-labs/enola/internal/extractors/detectnames"
	"github.com/enola-labs/enola/internal/facts"
	"github.com/enola-labs/enola/internal/fsm"
	"github.com/enola-labs/enola/internal/parallel"

	"github.com/enola-labs/enola/internal/extractors/inputscope"
	"github.com/enola-labs/enola/internal/factpath"
	sitter "github.com/tree-sitter/go-tree-sitter"
	typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

// TSExtractor extracts architectural facts from TypeScript/TSX source code using tree-sitter.
type TSExtractor struct {
	inputScope *inputscope.Scope
	// clients are the in-house HTTP clients the config declares for TypeScript, handed
	// over by the engine at registration and read-only afterwards.
	clients []clientspec.Spec
	// stateMachines are explicit repository-local machine adapters. They remain
	// immutable after registration, like client specs.
	stateMachines []fsm.Spec
	fsmCacheMu    sync.Mutex
	fsmCache      *fsmAnalyzerCache
}

// New creates a new TSExtractor.
func New() *TSExtractor {
	return &TSExtractor{}
}

func (e *TSExtractor) Name() string {
	return "typescript"
}

// SetClientSpecs implements clientspec.Consumer.
func (e *TSExtractor) SetClientSpecs(specs []clientspec.Spec) { e.clients = specs }

// SetStateMachineSpecs implements fsm.Consumer.
func (e *TSExtractor) SetStateMachineSpecs(specs []fsm.Spec) {
	e.stateMachines = append([]fsm.Spec(nil), specs...)
}

// ConfigKey implements plugin.ConfigKeyed: the declared clients decide which call sites
// become routes, so they are part of what a cached result was extracted under.
func (e *TSExtractor) ConfigKey() string {
	clientKey, machineKey := clientspec.Fingerprint(e.clients), fsm.Fingerprint(e.stateMachines)
	if machineKey == "" {
		return clientKey
	}
	return "clients=" + clientKey + "\x00fsm=" + machineKey
}

// Detect returns true if the repository (or one of its immediate subdirectories
// in the case of a monorepo) contains TypeScript markers.
func (e *TSExtractor) Detect(repoPath string) (bool, error) {
	return e.DetectFiles(repoPath, detectnames.Walk(repoPath, e.inputScope))
}

// unambiguousTSExts are the extensions that name this extractor's languages and
// nothing else. They are a strict SUBSET of what isTypeScriptFile claims, and the
// gap is the whole point: .js, .jsx, .mjs, .hbs and .graphql are all files a
// repository in any language may carry — a build script, a docs asset, a schema
// shared with a Go server — so detecting on them would make almost every repository
// a TypeScript one. Ownership may over-claim safely; detection may not.
var unambiguousTSExts = map[string]bool{
	".ts": true, ".tsx": true, ".vue": true, ".svelte": true, ".gts": true,
}

// DetectFiles implements plugin.FileListDetector.
//
// The marker search runs first and is unchanged — it is what finds the tsconfig or
// package.json that also tells Extract WHERE the project root is. What is new is the
// fallback: a repository whose TypeScript lives past findTSRoot's adaptive 2/8-level
// search was previously undetectable, which cost 178 files in the dart-sdk and 65 in
// roslyn, both of them TypeScript tooling parked deep inside a repository written in
// something else.
//
// Detecting without a root is already a state this extractor handles: a GraphQL-docs
// repository has reached Extract with findTSRoot returning no root since that arm was
// added, and every consumer of it pairs tsRoot with a repoPath fallback.
func (e *TSExtractor) DetectFiles(repoPath string, files []string) (bool, error) {
	inputScope := e.inputScope
	if _, found := findTSRoot(context.Background(), repoPath, inputScope); found {
		return true, nil
	}
	if hasGraphQLDocs(files) {
		return true, nil
	}
	for _, rel := range files {
		if detectnames.HasAnySegment(rel, "node_modules", "dist", "build", "out", "coverage") {
			continue
		}
		if unambiguousTSExts[strings.ToLower(filepath.Ext(rel))] {
			return true, nil
		}
	}
	return false, nil
}

// findTSRoot returns the directory that is the TypeScript project root, along
// with a boolean indicating whether one was found. Search depth adapts to
// repo structure: Java/Gradle projects nest UI code deep (src/main/resources/ui)
// so we search up to 8 levels; plain repos need at most 2.
func findTSRoot(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) (string, bool) {
	inputScope := inputscope.First(inputScopes)
	if hasTSMarkers(ctx, repoPath, inputScope) {
		return repoPath, true
	}
	maxDepth := 2
	if isDeepNestedProject(ctx, repoPath, inputScope) {
		maxDepth = 8
	}
	return searchTSRoot(ctx, repoPath, 0, maxDepth, inputScope)
}

func isDeepNestedProject(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) bool {
	inputScope := inputscope.First(inputScopes)
	markers := []string{
		"pom.xml", "build.gradle", "build.gradle.kts",
		"pyproject.toml", "setup.py", "setup.cfg", "requirements.txt",
	}
	for _, marker := range markers {
		if _, err := overlayStat(ctx, filepath.Join(repoPath, marker), inputScope); err == nil {
			return true
		}
	}
	return false
}

var tsSkipDirs = map[string]bool{
	"node_modules": true, "dist": true, ".next": true,
	"build": true, "out": true, "target": true, "vendor": true,
}

func searchTSRoot(ctx context.Context, dir string, depth, maxDepth int, inputScopes ...*inputscope.Scope) (string, bool) {
	inputScope := inputscope.First(inputScopes)
	if depth >= maxDepth {
		return "", false
	}
	entries, err := overlayReadDir(ctx, dir, inputScope)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || tsSkipDirs[entry.Name()] {
			continue
		}
		sub := filepath.Join(dir, entry.Name())
		if hasTSMarkers(ctx, sub, inputScope) {
			return sub, true
		}
		if found, ok := searchTSRoot(ctx, sub, depth+1, maxDepth, inputScope); ok {
			return found, true
		}
	}
	return "", false
}

// hasTSMarkers returns true if the directory looks like a project root this
// extractor should handle (TypeScript, or a JS framework it also parses).
func hasTSMarkers(ctx context.Context, dir string, inputScopes ...
// tsconfig.json (standard), tsconfig.base.json (Nx monorepo), or a Deno
// project's config — Deno ships TypeScript with no package.json at all
// (deno.json/deno.jsonc, import_map.json), so a Deno Slack app or service
// was undetectable by every package.json rule below.
*inputscope.Scope) bool {
	inputScope := inputscope.First(inputScopes)

	for _, name := range []string{"tsconfig.json", "tsconfig.base.json",
		"deno.json", "deno.jsonc", "import_map.json"} {
		if _, err := overlayStat(ctx, filepath.Join(dir, name), inputScope); err == nil {
			return true
		}
	}

	// @hotwired/stimulus marks the plain-JavaScript Rails frontend: a Hotwire
	// app has no tsconfig and none of the TS-ecosystem dependencies, yet ships
	// hundreds of production controllers this extractor parses natively — on one
	// Rails 8 app, 350+ files were invisible until this marker.
	for _, pkg := range []string{"typescript", "vue", "react", "svelte", "next", "nuxt", "ember-source",
		"@hotwired/stimulus", "@hotwired/turbo-rails"} {
		if hasPkgDependency(ctx, dir, pkg, inputScope) {
			return true
		}
	}

	// config/importmap.rb marks the same Rails frontend when importmap-rails
	// manages it: pins live in Ruby, so the app ships no package.json at all and
	// every package.json rule above is blind to it — an importmap app's whole
	// app/javascript tree (Stimulus controllers included) was claimed by this
	// extractor and never parsed.
	if _, err := overlayStat(ctx, filepath.Join(dir, "config", "importmap.rb"), inputScope); err == nil {
		return true
	}
	// A dependency-free plain-JavaScript package is still a JavaScript project:
	// a Node CLI with zero deps declares itself structurally (bin, main,
	// exports, type, workspaces, or any dependency map). Only a bare
	// name-holding stub — a marker file, not a package — stays undetected.
	return packageJSONDeclaresPackage(ctx, dir, inputScope)
}

func packageJSONDeclaresPackage(ctx context.Context, dir string, inputScopes ...*inputscope.Scope) bool {
	inputScope := inputscope.First(inputScopes)
	data, err := overlayReadFile(ctx, filepath.Join(dir, "package.json"), inputScope)
	if err != nil {
		return false
	}
	var p map[string]any
	if err := json.Unmarshal(data, &p); err != nil {
		return false
	}
	for _, key := range []string{"bin", "main", "exports", "type", "workspaces"} {
		if _, ok := p[key]; ok {
			return true
		}
	}
	for _, key := range []string{"dependencies", "devDependencies"} {
		if deps, ok := p[key].(map[string]any); ok && len(deps) > 0 {
			return true
		}
	}
	return false
}

// Extract parses TypeScript/TSX files and emits architectural facts.
func (e *TSExtractor) Extract(ctx context.Context, repoPath string, files []string) ([]facts.Fact, error) {
	inputScope := e.inputScope
	var allFacts []facts.Fact

	// Detect frameworks
	isNextJS := detectNextJS(ctx, repoPath, inputScope)
	nuxtPkgs := collectNuxtPackages(ctx, repoPath, inputScope)
	isNuxt := len(nuxtPkgs) > 0
	isSvelteKit := detectSvelteKit(ctx, repoPath, inputScope)
	isEmber := detectEmber(ctx, repoPath, inputScope)
	isReactNav := detectReactNavigation(ctx, repoPath, inputScope)
	isAngular := detectAngular(ctx, repoPath, inputScope)
	pkgGates := collectPackageGates(ctx, repoPath, inputScope)
	pkgDirSet := packageDirSet(pkgGates)
	pkgNames := collectPackageNames(ctx, repoPath, inputScope)
	isPrisma := pkgGates.anyPrisma

	// Parse tsconfig.json path aliases, one root per package for monorepos.
	aliasRoots := collectTSAliasRoots(ctx, repoPath, inputScope)

	// SvelteKit maps $lib by convention and may declare literal aliases in its
	// config even before `svelte-kit sync` has generated a tsconfig.
	if isSvelteKit {
		aliasRoots = withSvelteKitAliasFallbacks(ctx, repoPath, aliasRoots, inputScope)
	}
	if isNuxt {
		aliasRoots = withNuxtAliasFallbacks(ctx, repoPath, aliasRoots, nuxtPkgs, inputScope)
	}

	// Restrict to TypeScript files once, then parse them in parallel. The
	// framework flags and path aliases above are read-only, and extractFile is a
	// pure function of (src, relFile, …), so per-file work is independent. Results
	// are merged in file order for deterministic output.
	var tsFiles, htmlFiles []string
	knownFiles := make(map[string]bool)
	for _, relFile := range files {
		if isTypeScriptFile(relFile) {
			tsFiles = append(tsFiles, relFile)
			knownFiles[filepath.ToSlash(relFile)] = true
			continue
		}
		// An Angular component's template is a separate .html file, and the members
		// and child components it names are frequently referenced nowhere else. It is
		// read only in an Angular repository: everywhere else a .html file is a page,
		// a fixture or documentation, and scanning it would model nothing.
		if isAngular && isAngularTemplateFile(relFile) && !facts.IsTestPath(relFile) {
			htmlFiles = append(htmlFiles, relFile)
		}
	}
	pkgAliases := collectPackageAliases(ctx, repoPath, knownFiles, inputScope)
	nuxtPkgDirByName := invertPackageNames(pkgNames)
	nuxtAutoByPkg := map[string]map[string]string{}
	for _, p := range nuxtPkgs {
		nuxtAutoByPkg[p] = nuxtAutoComponentIndex(knownFiles, p, nuxtPkgs, pkgDirSet)
	}

	// Repo-wide pre-pass: resolve generated gRPC-web client stubs (service FQN +
	// RPC methods + client class) so per-file call-site detection can map a
	// `client.method(...)` call to its "/pkg.Service/Method" route. Built before
	// the parallel pass because a client's stub and its call sites usually live
	// in different files.
	// Read each source once, in parallel. GraphQL context needs a repository-wide
	// view before extraction, but it consumes these bytes rather than performing a
	// serial pre-pass that rereads every file from disk.
	type sourceResult struct {
		src []byte
		err error
	}
	readSources := parallel.MapFiles(ctx, tsFiles, func(relFile string) sourceResult {
		src, err := inputScope.ReadFile(filepath.Join(repoPath, relFile))
		return sourceResult{src: src, err: err}
	})
	sources := make(map[string][]byte, len(tsFiles))
	for i, read := range readSources {
		if read.err != nil {
			log.Printf("[ts-extractor] error reading %s: %v", tsFiles[i], read.err)
			continue
		}
		sources[tsFiles[i]] = read.src
	}
	grpcStubs := buildGRPCStubIndex(tsFiles, sources)
	graphqlServer := detectGraphQLServerUsage(tsFiles, sources)
	if isNuxt {
		aliasRoots = withNuxtRuntimeAliases(aliasRoots, sources, knownFiles, func(rel string) []byte {
			return sources[rel]
		}, nil, nil, nuxtPkgs, pkgDirSet, nuxtPkgDirByName)
	}

	exportCache := newNamedExportCache()
	fsmReadSource := func(rel string) []byte {
		return sources[filepath.ToSlash(rel)]
	}
	fsmAliasesFor := func(rel string) map[string]tsAlias {
		return mergePackageAliases(aliasesForDir(aliasRoots, factpath.Dir(rel)), pkgAliases)
	}
	fsmAnalyzer := e.newFSMAnalyzer(ctx, repoPath, knownFiles, fsmReadSource, fsmAliasesFor)
	perFile := parallel.MapFiles(ctx, tsFiles, func(relFile string) tsFileResult {
		src := sources[relFile]
		if src == nil {
			return tsFileResult{}
		}
		if isMinifiedSource(src) {
			// Minified/bundled artifact (e.g. a checked-in webpack/vendor bundle
			// served statically). Emitting facts for its obfuscated symbols
			// pollutes complexity/hotspot/performance analysis, so skip it.
			log.Printf("[ts-extractor] skipping minified/bundled file %s", relFile)
			return tsFileResult{}
		}
		aliases := mergePackageAliases(aliasesForDir(aliasRoots, factpath.Dir(relFile)), pkgAliases)
		fileNuxt, inNuxt := nuxtPackageForFile(nuxtPkgs, relFile, pkgDirSet)
		var auto map[string]string
		if inNuxt {
			auto = nuxtAutoByPkg[fileNuxt]
		}
		fileOrms, fileVue := pkgGates.forFile(pkgNames, relFile)
		var res tsFileResult
		res.facts, res.angular, res.angularRouter, res.angularInline, res.angularHTTP, res.clients = e.extractFile(src, relFile, isNextJS, fileVue, inNuxt, isSvelteKit, isEmber, isReactNav, isAngular, graphqlServer, fileOrms, aliases, knownFiles, func(rel string) []byte {
			return sources[rel]
		}, auto, grpcStubs, exportCache, nil, nil, nil)
		if fsmAnalyzer != nil {
			fsmFacts, _ := fsmAnalyzer.ExtractFile(relFile, src)
			res.facts = mergeFSMFacts(res.facts, fsmFacts)
		}
		// Routers, mounts and held-back routes for the repo-wide mount pass below.
		// Collected here because resolving an import needs this file's path aliases,
		// which are in scope only during the per-file walk. Same test-path gate as
		// the routes themselves: an e2e suite that mounts its own app contributes
		// no production surface.
		if !facts.IsTestPath(relFile) {
			res.routers = collectRouterFile(src, relFile, aliases, knownFiles)
		}
		return res
	})
	e.rememberFSMAnalyzer(fsmAnalyzer, knownFiles, fsmReadSource, fsmAliasesFor)
	nuxtExtraDirs := collectAddImportsDirs(sources)
	nuxtSources := sources
	if !isNuxt {
		nuxtSources = nil
	}
	sources = nil

	// Templates are scanned in parallel with no parser: an Angular template is not
	// HTML once its @if/@for blocks are in it, and both dialects are live in the
	// same repositories.
	templates := make(map[string]*angularTemplate, len(htmlFiles))
	if len(htmlFiles) > 0 {
		scans := parallel.MapFiles(ctx, htmlFiles, func(relFile string) *angularTemplate {
			src, err := inputScope.ReadFile(filepath.Join(repoPath, relFile))
			if err != nil {
				log.Printf("[ts-extractor] error reading %s: %v", relFile, err)
				return nil
			}
			return scanAngularTemplate(src, relFile)
		})
		for i, t := range scans {
			if t != nil {
				templates[htmlFiles[i]] = t
			}
		}
	}

	// Group files by directory for module detection. Files that produced no
	// facts (unreadable, or skipped as minified/bundled) do not register a
	// module, so a directory containing only skipped bundles (e.g. a vendored
	// scripts dir) stays out of the graph rather than surfacing as an empty module.
	modules := make(map[string]bool)
	routerFiles := make([]*routerFile, 0, len(perFile))
	var angular angularCounts
	var angularRouters []*angularRouterFile
	var angularHTTPFiles []*angularHTTPFile
	clientTotals := clientCounts{}
	var angularRoutes, angularRequests angularCounts
	inlineTemplates := map[string]*angularTemplate{}
	for i, res := range perFile {
		if res.routers != nil {
			routerFiles = append(routerFiles, res.routers)
		}
		angular.merge(res.angular)
		for name, t := range res.angularInline {
			inlineTemplates[name] = t
		}
		if res.angularRouter != nil {
			angularRouters = append(angularRouters, res.angularRouter)
		}
		if res.angularHTTP != nil {
			angularHTTPFiles = append(angularHTTPFiles, res.angularHTTP)
		}
		clientTotals.merge(res.clients)
		if len(res.facts) == 0 {
			continue
		}
		allFacts = append(allFacts, res.facts...)
		modules[factpath.Dir(tsFiles[i])] = true
	}

	// Express sub-routers mounted from another file. The per-file pass holds their
	// routes back rather than emitting a fragment path; this is where both halves
	// are visible and the true runtime path can be composed. See routermount.go.
	if mounted := composeRouterMounts(routerFiles); len(mounted) > 0 {
		allFacts = append(allFacts, mounted...)
		for _, f := range mounted {
			modules[factpath.Dir(f.File)] = true
		}
	}

	// Local-fact contract: keep io_direct, and set performs_io only on the same
	// symbol. Transitive caller tagging is intentionally not applied; reachability
	// belongs in graph queries. See applyDirectIOContract.
	if isNuxt {
		resolveNuxtAutoComposableCalls(allFacts, nuxtPkgs, nuxtExtraDirs, nuxtSources, nuxtPkgDirByName, pkgDirSet, knownFiles, func(rel string) []byte {
			return nuxtSources[rel]
		}, pkgAliases, exportCache, nil, nil)
	}
	applyDirectIOContract(allFacts)

	// Engine-relative routes compose onto their mount point here, where every
	// mount in the repo is visible; a per-file pass cannot see both sides.
	if isEmber {
		composeEngineMounts(allFacts)
	}

	// Angular's routes are composed here, where every route array and every lazy
	// mount in the repository is visible; a per-file pass can see only one end of a
	// loadChildren. See angularroutes.go.
	if routes, c := composeAngularRoutes(angularRouters); len(routes) > 0 || c.total() > 0 {
		allFacts = append(allFacts, routes...)
		for _, f := range routes {
			modules[factpath.Dir(f.File)] = true
		}
		angularRoutes.merge(c)
	}

	// Templates are joined to the components that own them here, where the members of
	// every class and the selector every component declared are both in hand.
	angularTemplateCounts := attachAngularTemplates(allFacts, templates, inlineTemplates)

	// Requests through an injected HttpClient are composed here: a base URL is a
	// static of one service and named by many, so the constants are only all in hand
	// once the repository is read. See angularhttp.go.
	if reqs, c := composeAngularRequests(angularHTTPFiles); len(reqs) > 0 || c.total() > 0 {
		allFacts = append(allFacts, reqs...)
		for _, f := range reqs {
			modules[factpath.Dir(f.File)] = true
		}
		angularRequests.merge(c)
	}

	// Every injects edge is made to name a symbol this snapshot holds, now that the
	// whole repository is assembled; see reconcileAngularInjects.
	if isAngular {
		angular.merge(reconcileAngularInjects(allFacts))
		angularRoutes.merge(resolveAngularLazyComponents(allFacts))
	}

	// What the injection pass could name, and what it could not, by cause. Emitted
	// only when there were injection sites at all — a zero from an extractor that
	// never looked reads the same as a zero from one that did, which is the whole
	// failure this fact exists to prevent.
	if angular.total() > 0 {
		if f, ok := extcoverage.Fact(repoPath, "typescript:angular-di", "angular_inject",
			angular.resolved, angular.unresolved); ok {
			allFacts = append(allFacts, f)
		}
	}
	if angularTemplateCounts.total() > 0 {
		if f, ok := extcoverage.Fact(repoPath, "typescript:angular-templates", "angular_template_ref",
			angularTemplateCounts.resolved, angularTemplateCounts.unresolved); ok {
			allFacts = append(allFacts, f)
		}
	}
	if angularRequests.total() > 0 {
		if f, ok := extcoverage.Fact(repoPath, "typescript:angular-requests", "angular_http_call",
			angularRequests.resolved, angularRequests.unresolved); ok {
			allFacts = append(allFacts, f)
		}
	}
	if angularRoutes.total() > 0 {
		if f, ok := extcoverage.Fact(repoPath, "typescript:angular-routes", "angular_route",
			angularRoutes.resolved, angularRoutes.unresolved); ok {
			allFacts = append(allFacts, f)
		}
	}

	// One account per declared client in this repository, including a client that found
	// nothing here; see clientCoverageFacts.
	if len(e.clients) > 0 {
		allFacts = append(allFacts, clientCoverageFacts(repoPath, e.clients, clientTotals)...)
	}

	// Prisma models live in schema.prisma — a separate DSL, so tree-sitter never sees it.
	// Read it off-glob, the same way package.json and tsconfig.json already are.
	if isPrisma {
		ff, _ := extractPrismaStorage(ctx, repoPath, inputScope)
		allFacts = append(allFacts, ff...)
	}

	// Emit module facts for each directory
	// The workspace project each directory belongs to, where the repository states
	// one. A monorepo's unit of ownership is its project, not its directory, and
	// every reading that groups by unit was inferring the boundary from the path.
	var projects map[string]string
	if isAngular {
		projects = angularProjectNames(ctx, repoPath, inputScope)
	}
	allFacts = appendTSDirectoryModules(allFacts, modules, pkgNames, projects)

	return allFacts, nil
}

func appendTSDirectoryModules(allFacts []facts.Fact, dirs map[string]bool, pkgNames, projects map[string]string) []facts.Fact {
	for dir := range dirs {
		props := map[string]any{"language": "typescript"}
		if name := nearestPackageName(pkgNames, dir); name != "" {
			props["package_name"] = name
		}
		if name := nearestProjectName(projects, dir); name != "" {
			props["workspace_project"] = name
		}
		allFacts = append(allFacts, facts.Fact{
			Kind:  facts.KindModule,
			Name:  dir,
			File:  dir,
			Props: props,
		})
	}
	return allFacts
}

// extractCtx bundles the per-file state threaded through declaration extraction
// so symbols can be enriched with React/Next.js semantic classification.
type extractCtx struct {
	src               []byte
	relFile           string
	dir               string
	isTSX             bool
	isNextJS          bool
	isVue             bool
	isNuxt            bool
	isSvelteKit       bool
	orms              ormFlags
	importMap         map[string]string
	importFiles       map[string]string // local import name → known source file of that specifier
	nsDirs            map[string]string // `import * as ns` local → module directory
	nsIndex           map[string]string // `import * as ns` local → resolved module file
	namedImports      map[string]namedImportOrigin
	nsImports         map[string]string   // `import * as ns` local → original specifier
	externalNames     map[string]bool     // locals bound to external (npm/node:) specifiers
	virtualNames      map[string]bool     // locals bound to framework virtual modules (#imports/#app)
	localNames        map[string]bool     // file-scope function/const names that may own a local call
	localTargets      map[string]string   // lexical module-block names to their file-owned symbol identity
	symbolScope       string              // structural ordinal path for declarations inside module blocks
	scopedSymbolNames map[string]bool     // emitted module-block symbols are never module exports
	scriptMode        bool                // true for TypeScript/JavaScript files with shared script globals
	commonJS          commonJSBindings    // module/exports are synthetic only when not rebound locally
	imports           emberImportBindings // the file's import table, read for the module a superclass identifier came from
	ioBindings        map[string]bool     // local names bound to imports from a network module (I/O sinks)
	knownFiles        map[string]bool     // repo-relative (slash) paths of all indexed TS/JS files
	aliases           map[string]tsAlias  // this directory's tsconfig path aliases, for resolving an import written as a bare specifier
	readSrc           func(string) []byte // known file bytes for following named re-exports
	exportCache       *namedExportCache
	sideReads         map[string]bool
	spans             *tsDeclSpans // byte ranges of emitted declarations; nil keeps every reference on the file
	elements          []facts.Fact // declaration facts the reference pass attributes uses to
}

func (e *TSExtractor) extractFile(src []byte, relFile string, isNextJS, isVue, isNuxt, isSvelteKit, isEmber, isReactNav, isAngular bool, graphqlServer graphqlServerContext, orms ormFlags, aliases map[string]tsAlias, knownFiles map[string]bool, readSrc func(string) []byte, nuxtAutoComponents map[string]string, grpcStubs *grpcStubIndex, exportCache *namedExportCache, onDefaultExport func(string), sideReads, resolutionSpecs map[string]bool) ([]facts.Fact, angularCounts, *angularRouterFile, map[string]*angularTemplate, *angularHTTPFile, clientCounts) {
	// The grammar is chosen here, so the kind table is too: TypeScript and TSX assign
	// different meanings to the same symbol ids, and everything below reads node kinds
	// through this table. See kinds.go.
	isTSX := strings.HasSuffix(relFile, ".tsx") || strings.HasSuffix(relFile, ".jsx")
	kinds := tsKindsFor(isTSX)

	if isVueFile(relFile) {
		ff := e.extractVueSFC(kinds, src, relFile, isNuxt, aliases, nuxtAutoComponents, knownFiles, readSrc, exportCache, sideReads)
		return ensureFileRef(ff, relFile), angularCounts{}, nil, nil, nil, nil
	}
	if isSvelteFile(relFile) {
		ff := e.extractSvelteSFC(kinds, src, relFile, isSvelteKit, aliases, knownFiles, readSrc, exportCache, sideReads)
		return ensureFileRef(ff, relFile), angularCounts{}, nil, nil, nil, nil
	}
	if isGraphQLDocFile(relFile) {
		if facts.IsTestPath(relFile) {
			return nil, angularCounts{}, nil, nil, nil, nil
		}
		if graphqlServer.sdlDocuments[filepath.ToSlash(relFile)] {
			if routes := extractGraphQLServerSDLDocument(src, relFile); len(routes) > 0 {
				return routes, angularCounts{}, nil, nil, nil, nil
			}
		}
		return extractGraphQLClientOps(string(src), relFile, facts.RouteSourceGraphQLOperation), angularCounts{}, nil, nil, nil, nil
	}
	if isHbsFile(relFile) {
		// Handlebars is only modeled where Ember's resolver gives the names
		// deterministic meaning; a lone .hbs in a non-Ember repo stays out.
		if !isEmber {
			return nil, angularCounts{}, nil, nil, nil, nil
		}
		return e.extractEmberHbs(src, relFile, knownFiles), angularCounts{}, nil, nil, nil, nil
	}
	// A Glimmer template-tag file is TypeScript/JavaScript with embedded
	// <template> blocks: blank the blocks in place (newlines preserved, so every
	// Line below stays true to the original file) and parse the remainder with
	// the standard grammar. The sliced-out segments feed emberEnrich after the
	// declaration pass.
	var emberSegments []emberTemplateSegment
	isEmberFile := isEmberTemplateTagFile(relFile)
	if isEmberFile {
		src, emberSegments = blankEmberTemplates(src)
	}

	var result []facts.Fact

	// Parse openapi-typescript generated files for backend API route dependencies.
	// These are client-role route facts showing which backend routes the TS code calls.
	if openapiRoutes := extractOpenAPITypescriptFacts(src, relFile); len(openapiRoutes) > 0 {
		result = append(result, openapiRoutes...)
	}

	// Hand-written fetch / makeRequest / axios API calls are also client-role routes
	// — but only from PRODUCTION code. A test's HTTP traffic is not an architectural
	// dependency: an e2e suite driving supertest against its own service would
	// otherwise become hundreds of outbound client routes, inflate that service's
	// edge_coverage, and — because those paths really do match another repo's server
	// routes — fabricate a cross-repo dependency edge out of test traffic. Same
	// principle as GAP-XL-15, which keeps test_ref facts out of the coupling graph.
	// facts.IsTestPath is the single shared definition (internal/facts/testpath.go);
	// resolving test-ness here rather than with a local suffix list is deliberate —
	// the copies that predated it had drifted apart in both directions.
	if !facts.IsTestPath(relFile) {
		if graphqlServer.enabled {
			result = append(result, extractGraphQLServerSDL(src, relFile)...)
		}
		result = append(result, extractHTTPClientFactsDeps(src, relFile, httpClientDeps{
			knownFiles: knownFiles,
			readSrc:    readSrc,
			sideReads:  sideReads,
		})...)
		// Call-registered server routes (Express/Fastify/Hono/Koa). Same test-path
		// gate: an e2e suite that spins up its own app would otherwise contribute
		// server routes no production client calls.
		result = append(result, extractServerRouteFacts(src, relFile)...)
	}

	// gRPC-web client call sites become client-role routes to "/pkg.Service/Method".
	result = append(result, extractGRPCClientFacts(src, relFile, grpcStubs)...)

	lang := typescript.LanguageTypescript()
	if isTSX {
		lang = typescript.LanguageTSX()
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(lang)); err != nil {
		return result, angularCounts{}, nil, nil, nil, nil
	}

	tree := parseSourceForFile(parser, src, relFile)
	defer tree.Close()

	root := tree.RootNode()
	// This file's export index is derivable from the tree we just built: the
	// summary scan parses the same bytes with the same grammar to answer a
	// question this root already answers. Offer it to the session cache before
	// anything asks, so the answer is ready without a second parse. Only a
	// context-free index is offered (buildNamedExportIndex decides), and only
	// for a file whose bytes match a later scan. Ember template-tag files are
	// blanked before this parse, and parseNamedExportIndex blanks the same way,
	// so the tree is a faithful stand-in. Adoption never replaces an existing
	// entry, so a scan that already ran still wins and nothing an earlier
	// consumer saw can change underneath it.
	if exportCache != nil {
		if idx, contextFree := buildNamedExportIndex(relFile, src, kinds, root, aliases, knownFiles); idx != nil {
			if onDefaultExport != nil {
				onDefaultExport(idx.defaultName)
			}
			if contextFree {
				exportCache.adopt(relFile, idx)
			}
		}
	}
	if !facts.IsTestPath(relFile) {
		result = append(result, extractGraphQLTagFactsAST(src, relFile, kinds, isTSX, root)...)
		text := string(src)
		fetchBody := hasGraphQLFetchBodyCandidate(text)
		clientCandidate := strings.Contains(text, "graphql-request") || fetchBody
		var graphqlBindings graphqlImportBindings
		if clientCandidate || graphqlServer.enabled {
			graphqlBindings = collectGraphQLImportBindings(kinds, root, src)
		}
		if clientCandidate {
			result = append(result, extractGraphQLClientCallFactsAST(src, relFile, kinds, root, fetchBody, graphqlBindings)...)
		}
		if graphqlServer.enabled {
			result = append(result, extractGraphQLCodeFirstAST(src, relFile, kinds, root, graphqlBindings)...)
		}
		result = append(result, extractTSKafkaFacts(kinds, root, src, relFile)...)
	}

	// Extract from the tree
	result = append(result, e.extractImports(kinds, root, src, relFile, aliases, knownFiles, isSvelteKit)...)

	ctx := &extractCtx{
		src:         src,
		relFile:     relFile,
		dir:         factpath.Dir(relFile),
		isTSX:       isTSX,
		isNextJS:    isNextJS,
		isVue:       isVue,
		isNuxt:      isNuxt,
		isSvelteKit: isSvelteKit,
		orms:        orms,
		imports:     buildEmberImportBindings(kinds, root, src, relFile, aliases),
		ioBindings:  buildIOImportBindings(kinds, root, src),
		knownFiles:  knownFiles,
		aliases:     aliases,
		readSrc:     readSrc,
		exportCache: exportCache,
		sideReads:   sideReads,
		spans:       &tsDeclSpans{},
	}
	ctx.importMap, ctx.importFiles, ctx.nsDirs, ctx.nsIndex = buildImportSymbols(kinds, root, src, relFile, aliases, knownFiles, readSrc, exportCache, sideReads)
	ctx.namedImports, ctx.nsImports = collectImportOrigins(kinds, root, src)
	ctx.externalNames, ctx.virtualNames = collectImportNameClasses(kinds, root, src, relFile, aliases)
	ctx.localNames = collectFileScopeCallNames(kinds, root, src)
	ctx.scriptMode = isTSScriptMode(kinds, root, relFile, src)
	decls := e.extractDeclarations(kinds, root, ctx)

	// A declaration may be exported via a separate `export { A, B }` clause or
	// `export default Name` statement rather than an inline `export` keyword.
	// Mark the corresponding symbols as exported.
	if exported := collectExportedLocalNames(kinds, root, src, ctx.commonJS); len(exported) > 0 {
		for i := range decls {
			if decls[i].Kind != facts.KindSymbol {
				continue
			}
			local := decls[i].Name[strings.LastIndexByte(decls[i].Name, '.')+1:]
			if exported[local] && !ctx.scopedSymbolNames[decls[i].Name] {
				decls[i].Props["exported"] = true
			}
		}
	}
	result = append(result, decls...)
	qualifyImplements(result, ctx.importMap, ctx.dir)
	if !facts.IsTestPath(relFile) {
		if extra := bindGraphQLSchemaResolvers(kinds, root, src, relFile, result, ctx.importMap); len(extra) > 0 {
			result = append(result, extra...)
		}
	}

	// Whole-file reference pass (JSX component rendering, imported-identifier values
	// like route configs, namespace member access, require()-bound names). Emitted as
	// a KindFileRef so file-scope references the per-function call walk cannot see do
	// not leave used code mis-reported as dead.
	ctx.elements = result
	result = append(result, e.collectTSFileRefs(kinds, root, ctx, aliases, facts.KindFileRef)...)

	// Detect Next.js routes
	if isNextJS {
		if routeFact := detectRoute(relFile); routeFact != nil {
			result = append(result, *routeFact)
		}
	}

	// Ember: classify component/service/model classes, attach strict-mode
	// template references, record @service injections for the ember-resolver
	// binder, and emit the router map's page routes.
	if isEmberFile || isEmber {
		result = emberEnrich(kinds, result, root, src, relFile, aliases, emberSegments)
	}
	if isReactNav && !facts.IsTestPath(relFile) {
		result = append(result, extractReactNavScreens(kinds, root, src, relFile, aliases)...)
		result = attachReactNavLinks(kinds, result, root, src, relFile)
	}
	if isEmber && isEmberRouterFile(relFile) {
		result = append(result, extractEmberRoutes(kinds, root, src, relFile)...)
	}
	if isEmber {
		if engine, ok := isEmberEngineRoutesFile(relFile); ok {
			result = append(result, extractEmberEngineRoutes(kinds, root, src, relFile, engine)...)
		}
	}

	// Angular: classify the decorator-declared classes and attach the edges their
	// dependency injection declares. A post-pass over the declaration facts, as
	// emberEnrich is, because the decorator that decides a class's role sits above
	// the node the declaration walk stopped at.
	var angular angularCounts
	var router *angularRouterFile
	var inlineTemplates map[string]*angularTemplate
	var httpFile *angularHTTPFile
	if isAngular {
		result, angular, inlineTemplates, httpFile = angularEnrich(kinds, result, root, ctx, aliases)
		// The route arrays and router calls this file declares, for the repo-wide
		// walk in composeAngularRoutes. A test file's router configures a fixture,
		// not the application, the same gate the server-route passes apply.
		if !facts.IsTestPath(relFile) && declaresAngularRouting(src) {
			router = collectAngularRouterFile(kinds, root, ctx, aliases)
		}
	}

	// Requests through in-house clients the config declares. Not gated on a framework:
	// the declared receiver type is what makes a call a request, in a NestJS service as
	// much as anywhere. Test files excluded, as every other route pass excludes them.
	// See configuredclient.go.
	var clients clientCounts
	if len(e.clients) > 0 && !facts.IsTestPath(relFile) {
		var configured []facts.Fact
		configured, clients = configuredClientFacts(kinds, root, ctx, e.clients)
		result = append(result, configured...)
	}

	// Detect Vue Router configuration files
	if (isVue || isNuxt) && containsCreateRouterCall(kinds, root, src) {
		result = append(result, facts.Fact{
			Kind: facts.KindRoute,
			Name: relFile,
			File: relFile,
			Line: 1,
			Props: map[string]any{
				"type":      "router_config",
				"language":  "typescript",
				"framework": "vue",
			},
		})
		result = append(result, extractVueRouterRoutes(kinds, root, src, relFile, aliases)...)
	}
	// Nuxt accepts render-function pages in addition to .vue SFCs. Vue pages take
	// the early SFC return above and are emitted by extractVueSFC; emit the other
	// supported extensions here.
	if isNuxt && !isVueFile(relFile) {
		if route := detectNuxtConventionPage(relFile, knownFiles); route != nil {
			attachSameFilePageHandler(route, result, relFile)
			result = append(result, *route)
		}
	}
	if !facts.IsTestPath(relFile) {
		result = append(result, extractNitroFacts(kinds, root, src, relFile, isNuxt, aliases, knownFiles, readSrc, sideReads, resolutionSpecs, result)...)
		result = append(result, extractExtendPagesFacts(kinds, root, src, relFile, aliases, knownFiles, readSrc, sideReads, resolutionSpecs)...)
	}

	return ensureFileRef(result, relFile), angular, router, inlineTemplates, httpFile, clients
}

func (e *TSExtractor) extractImports(kinds *tsutil.KindTable, root *sitter.Node, src []byte, relFile string, aliases map[string]tsAlias, knownFiles map[string]bool, isSvelteKit bool) []facts.Fact {
	var result []facts.Fact
	dir := factpath.Dir(relFile)
	depNameTarget := func(file, replaySpec string) string {
		nameTarget := file
		if _, query, ok := splitViteVersionQuery(replaySpec); ok && !strings.HasSuffix(nameTarget, query) {
			nameTarget += query
		}
		return nameTarget
	}
	emit := func(importPath string, line int, isReexport, dynamic bool) {
		file, moduleDir, replaySpec, isExternal := bindImportTarget(importPath, dir, aliases, knownFiles)
		importSource := "internal"
		if isExternal {
			importSource = "external"
		}
		if isSvelteKit && isSvelteKitVirtualImport(importPath) {
			importSource = facts.DepSourceFramework
		}
		props := map[string]any{
			"language":           "typescript",
			"source":             importSource,
			facts.PropImportSpec: replaySpec,
		}
		if isReexport {
			props["reexport"] = true
		}
		if dynamic {
			props["dynamic"] = true
		}
		target := file
		if moduleDir != "" {
			target = moduleDir
			props[facts.PropTargetFile] = file
		}
		// Keep RelImports.Target on the owning module directory (so graphsession
		// resolves the edge to KindModule), while naming the dependency fact
		// after the resolved target file (plus any Vite ?v= instance query) so
		// multiple imports from one file into the same directory get distinct
		// FactIDs instead of colliding on dir -> moduleDir.
		nameTarget := depNameTarget(file, replaySpec)
		result = append(result, facts.Fact{
			Kind:  facts.KindDependency,
			Name:  dir + " -> " + nameTarget,
			File:  relFile,
			Line:  line,
			Props: props,
			Relations: []facts.Relation{
				{Kind: facts.RelImports, Target: target},
			},
		})
	}

	for i := range root.ChildCount() {
		child := root.Child(i)

		// export_statement only has a "source" field for re-exports
		// (export * from / export { X } from), not local declarations.
		var source *sitter.Node
		isReexport := false
		switch kindOf(kinds, child) {
		case "import_statement":
			source = findChildByKind(kinds, child, "string")
		case "export_statement":
			source = child.ChildByFieldName("source")
			isReexport = true
		default:
			continue
		}
		if source == nil {
			continue
		}
		emit(strings.Trim(nodeText(source, src), `"'`), int(child.StartPosition().Row)+1, isReexport, false)
	}

	// CommonJS require() and dynamic import() calls are the only import mechanism in
	// server/build/task trees and code-split call sites; capture them as dependency
	// edges too so those graphs are not invisible. These calls can be nested anywhere.
	// A static `import type` of the same module is a different site (and a different
	// fact line) than `await import()`; do not drop the dynamic edge as a duplicate.
	seenDep := make(map[string]bool)
	var walkDeps func(n *sitter.Node)
	walkDeps = func(n *sitter.Node) {
		if n == nil {
			return
		}
		if importPath, ok := dynamicImportSpecifier(kinds, n, src); ok {
			file, _, replaySpec, _ := bindImportTarget(importPath, dir, aliases, knownFiles)
			name := dir + " -> " + depNameTarget(file, replaySpec)
			if !seenDep[name] {
				seenDep[name] = true
				emit(importPath, int(n.StartPosition().Row)+1, false, true)
			}
			return
		}
		for i := range n.ChildCount() {
			walkDeps(n.Child(i))
		}
	}
	walkDeps(root)

	return result
}

// dynamicImportSpecifier returns the string specifier of require("x") or import("x").
func dynamicImportSpecifier(kinds *tsutil.KindTable, n *sitter.Node, src []byte) (string, bool) {
	if n == nil {
		return "", false
	}
	switch kindOf(kinds, n) {
	case "call_expression":
		fn := n.ChildByFieldName("function")
		if fn == nil {
			return "", false
		}
		isRequire := kindOf(kinds, fn) == "identifier" && nodeText(fn, src) == "require"
		isDynImport := kindOf(kinds, fn) == "import" || kindOf(kinds, fn) == "import_expression"
		if !isRequire && !isDynImport {
			return "", false
		}
		if strArg := findChildByKind(kinds, n.ChildByFieldName("arguments"), "string"); strArg != nil {
			return strings.Trim(nodeText(strArg, src), `"'`), true
		}
	case "import_expression":
		if strArg := findChildByKind(kinds, n, "string"); strArg != nil {
			return strings.Trim(nodeText(strArg, src), `"'`), true
		}
		if strArg := findChildByKind(kinds, n.ChildByFieldName("arguments"), "string"); strArg != nil {
			return strings.Trim(nodeText(strArg, src), `"'`), true
		}
	}
	return "", false
}

func (e *TSExtractor) extractDeclarations(kinds *tsutil.KindTable, root *sitter.Node, ctx *extractCtx) []facts.Fact {
	ctx.commonJS = collectCommonJSModuleBindings(kinds, root, ctx.src)
	if ctx.scopedSymbolNames == nil {
		ctx.scopedSymbolNames = make(map[string]bool)
	}
	var result []facts.Fact
	for i := range root.ChildCount() {
		result = append(result, e.extractNode(kinds, root.Child(i), ctx, false, "")...)
	}
	for _, scope := range collectTSModuleBlockScopes(kinds, root, ctx.src, ctx.dir) {
		scoped := *ctx
		scoped.symbolScope = scope.id
		scoped.localNames = copyTSNameSet(ctx.localNames)
		scoped.localTargets = copyTSNameTargets(scope.inheritedTargets)
		for name, target := range scope.targets {
			scoped.localTargets[name] = target
		}
		for name := range scoped.localTargets {
			scoped.localNames[name] = true
		}
		for _, decl := range scope.declarations {
			factsForDecl := e.extractNode(kinds, decl, &scoped, false, "")
			for _, f := range factsForDecl {
				if f.Kind == facts.KindSymbol {
					ctx.scopedSymbolNames[f.Name] = true
				}
			}
			result = append(result, factsForDecl...)
		}
	}
	return result
}

type tsModuleBlockScope struct {
	node             *sitter.Node
	id               string
	declarations     []*sitter.Node
	targets          map[string]string
	inheritedTargets map[string]string
}

func copyTSNameSet(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for name, present := range in {
		out[name] = present
	}
	return out
}

func copyTSNameTargets(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for name, target := range in {
		out[name] = target
	}
	return out
}

func tsSymbolIdentity(ctx *extractCtx, name string) string {
	if ctx != nil && ctx.symbolScope != "" {
		return ctx.dir + "." + ctx.symbolScope + "." + name
	}
	if ctx == nil {
		return name
	}
	return ctx.dir + "." + name
}

func tsModuleBlockDeclaration(kinds *tsutil.KindTable, n *sitter.Node) bool {
	if n == nil {
		return false
	}
	switch kindOf(kinds, n) {
	case "function_declaration", "generator_function_declaration", "class_declaration", "abstract_class_declaration",
		"lexical_declaration", "interface_declaration", "type_alias_declaration", "enum_declaration", "internal_module", "module":
		return true
	default:
		return false
	}
}

func tsModuleBlockDeclarations(kinds *tsutil.KindTable, n *sitter.Node) []*sitter.Node {
	var out []*sitter.Node
	if n == nil {
		return out
	}
	for i := range n.NamedChildCount() {
		child := n.NamedChild(i)
		if tsModuleBlockDeclaration(kinds, child) {
			out = append(out, child)
			continue
		}
		// A switch has one lexical scope shared by its cases. Case labels are
		// containers, not independent scopes, so collect their direct declarations
		// into the switch body owner.
		if kindOf(kinds, n) == "switch_body" && (kindOf(kinds, child) == "switch_case" || kindOf(kinds, child) == "switch_default") {
			for j := range child.NamedChildCount() {
				stmt := child.NamedChild(j)
				if tsModuleBlockDeclaration(kinds, stmt) {
					out = append(out, stmt)
				}
			}
		}
	}
	return out
}

func tsModuleBlockNames(kinds *tsutil.KindTable, decl *sitter.Node, src []byte) []string {
	seen := make(map[string]bool)
	var names []string
	for _, name := range append(tsDeclLexicalNames(kinds, decl, src), tsDeclTypeNames(kinds, decl, src)...) {
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// collectTSModuleBlockScopes finds declarations in control-flow blocks directly
// owned by the module. It deliberately stops at function-like nodes: function-nested
// declaration policy is separate, and sibling lexical blocks receive separate symbol
// identities and bindings.
func collectTSModuleBlockScopes(kinds *tsutil.KindTable, root *sitter.Node, src []byte, dir string) []tsModuleBlockScope {
	var scopes []tsModuleBlockScope
	if root == nil {
		return scopes
	}
	var walkControl func(*sitter.Node, map[string]string, []int, *int)
	visitBlock := func(block *sitter.Node, inherited map[string]string, path []int) {
		if block == nil || tsIsFunctionLike(kindOf(kinds, block)) {
			return
		}
		// The path counts only extracted lexical blocks. It is unaffected by
		// comments, whitespace, or ordinary statements. Adding or reordering
		// sibling scope-bearing blocks can still change their ordinal identities.
		var id strings.Builder
		id.WriteString("block")
		for _, ordinal := range path {
			id.WriteByte('_')
			id.WriteString(strconv.Itoa(ordinal))
		}
		scopeID := id.String()
		decls := tsModuleBlockDeclarations(kinds, block)
		targets := make(map[string]string)
		for _, decl := range decls {
			for _, name := range tsModuleBlockNames(kinds, decl, src) {
				targets[name] = dir + "." + scopeID + "." + name
			}
		}
		scopes = append(scopes, tsModuleBlockScope{
			node: block, id: scopeID, declarations: decls, targets: targets,
			inheritedTargets: copyTSNameTargets(inherited),
		})
		visible := copyTSNameTargets(inherited)
		for name, target := range targets {
			visible[name] = target
		}
		childOrdinal := 0
		for i := range block.NamedChildCount() {
			child := block.NamedChild(i)
			if !tsModuleBlockDeclaration(kinds, child) {
				walkControl(child, visible, path, &childOrdinal)
			}
		}
	}
	walkControl = func(n *sitter.Node, inherited map[string]string, parentPath []int, nextOrdinal *int) {
		if n == nil || tsIsFunctionLike(kindOf(kinds, n)) {
			return
		}
		switch kindOf(kinds, n) {
		case "statement_block", "switch_body":
			path := append(append([]int(nil), parentPath...), *nextOrdinal)
			(*nextOrdinal)++
			visitBlock(n, inherited, path)
		case "if_statement", "else_clause", "try_statement", "catch_clause", "finally_clause",
			"for_statement", "for_in_statement", "while_statement", "do_statement", "switch_statement", "labeled_statement", "with_statement":
			for i := range n.NamedChildCount() {
				child := n.NamedChild(i)
				k := kindOf(kinds, child)
				if k == "statement_block" || k == "switch_body" || k == "else_clause" || k == "catch_clause" || k == "finally_clause" || k == "if_statement" || k == "try_statement" || k == "for_statement" || k == "for_in_statement" || k == "while_statement" || k == "do_statement" || k == "switch_statement" || k == "labeled_statement" || k == "with_statement" {
					walkControl(child, inherited, parentPath, nextOrdinal)
				}
			}
		}
	}
	topLevelOrdinal := 0
	for i := range root.NamedChildCount() {
		child := root.NamedChild(i)
		walkControl(child, nil, nil, &topLevelOrdinal)
	}
	return scopes
}

// extractNode emits facts for a single declaration node. fallbackName supplies a
// name for anonymous default-exported declarations (e.g. `export default function
// () {}`), derived from the file name; it is ignored when the declaration has its
// own name.
func (e *TSExtractor) extractNode(kinds *tsutil.KindTable, node *sitter.Node, ctx *extractCtx, isExported bool, fallbackName string) []facts.Fact {
	var result []facts.Fact
	src, dir, relFile := ctx.src, ctx.dir, ctx.relFile

	switch kindOf(kinds, node) {
	case "export_statement":
		isDefault := hasChildKind(kinds, node, "default")
		fb := ""
		if isDefault {
			fb = fileSymbolName(relFile)
		}
		// Named/inline declaration inside the export.
		if decl := firstDeclChild(kinds, node); decl != nil {
			result = e.extractNode(kinds, decl, ctx, true, fb)
			if k := kindOf(kinds, decl); (k == "class_declaration" || k == "abstract_class_declaration") && len(result) > 0 {
				// `@dec export class X` puts the decorators outside the class node.
				for i := range node.ChildCount() {
					if d := node.Child(i); kindOf(kinds, d) == "decorator" {
						ctx.addSpan(d, result[0])
					}
				}
			}
			return result
		}
		// Anonymous default export of a value: name it after the file.
		if isDefault {
			for _, k := range []string{"as_expression", "satisfies_expression", "non_null_expression", "parenthesized_expression", "function_expression", "generator_function", "class", "arrow_function", "call_expression", "object", "array"} {
				if c := findChildByKind(kinds, node, k); c != nil {
					result = e.extractNode(kinds, c, ctx, true, fb)
					// Unparenthesized functions and classes are declarations to
					// TypeScript; anything else is an export assignment, which
					// ends after any wrapper and semicolon.
					if k != "function_expression" && k != "generator_function" && k != "class" {
						// The value's own symbol comes first; members of a class
						// value follow it and keep their own ends.
						for i := range result {
							if result[i].Kind == facts.KindSymbol {
								result[i].EndLine = endThroughSemicolon(c, declEndLine(c))
								break
							}
						}
					}
					return result
				}
			}
		}

	case "function_declaration", "function_expression", "generator_function_declaration", "generator_function":
		name := findChildByKind(kinds, node, "identifier")
		symbolName := fallbackName
		if name != nil {
			symbolName = nodeText(name, src)
		}
		if symbolName == "" {
			break
		}
		result = append(result, e.funcSymbol(kinds, node, node, ctx, symbolName, isExported))

	case "arrow_function":
		if fallbackName != "" {
			result = append(result, e.funcSymbol(kinds, node, node, ctx, fallbackName, isExported))
		}

	case "parenthesized_expression":
		if inner := node.NamedChild(0); inner != nil && fallbackName != "" {
			return e.extractNode(kinds, inner, ctx, isExported, fallbackName)
		}

	case "as_expression", "satisfies_expression", "non_null_expression":
		if value := node.ChildByFieldName("expression"); value != nil && fallbackName != "" {
			return e.extractNode(kinds, value, ctx, isExported, fallbackName)
		}
		if value := node.NamedChild(0); value != nil && fallbackName != "" {
			return e.extractNode(kinds, value, ctx, isExported, fallbackName)
		}

	case "object", "array":
		if fallbackName != "" {
			result = append(result, e.valueSymbol(kinds, node, node, ctx, fallbackName, isExported))
		}

	case "call_expression":
		// Reached for `export default memo(...)` / `forwardRef(...)` / ordinary values.
		if fallbackName != "" {
			if isKnownFunctionValueCall(kinds, node, src, ctx) {
				result = append(result, e.funcSymbol(kinds, node, node, ctx, fallbackName, isExported))
			} else {
				result = append(result, e.valueSymbol(kinds, node, node, ctx, fallbackName, isExported))
			}
		}

	case "class_declaration", "abstract_class_declaration", "class":
		name := findChildByKind(kinds, node, "type_identifier")
		symbolName := fallbackName
		if name != nil {
			symbolName = nodeText(name, src)
		}
		if symbolName == "" {
			break
		}
		f := facts.Fact{
			Kind:    facts.KindSymbol,
			Name:    tsSymbolIdentity(ctx, symbolName),
			File:    relFile,
			Line:    int(node.StartPosition().Row) + 1,
			EndLine: declEndLine(node),
			Props: map[string]any{
				"symbol_kind": facts.SymbolClass,
				"exported":    isExported,
				"language":    "typescript",
			},
			Relations: []facts.Relation{
				{Kind: facts.RelDeclares, Target: dir},
			},
		}

		// A TS `abstract class` is an abstraction (has unimplemented members and
		// cannot be instantiated) — tag it so package-metrics counts it toward
		// abstractness, matching Java/Kotlin/Python. Plain classes stay concrete.
		if kindOf(kinds, node) == "abstract_class_declaration" {
			f.Props["abstract"] = true
		}

		// The base class the source names, and the module the file imported that
		// name from. No relation accompanies them: the identifier alone is not a
		// symbol identity (409 classes in one frontend write the same `Controller`
		// against two unrelated base classes), and the local name a default or
		// aliased import binds is not the name the exporting file declares, so an
		// edge built from either would be a resolution nothing measured.
		if super := tsSuperclassName(kinds, node, src); super != "" {
			f.Props[superclassProp] = super
			if module := ctx.imports.modules[super]; module != "" {
				f.Props[superclassModuleProp] = module
			}
		}

		// Check for implements clause (nested under class_heritage)
		for j := range node.ChildCount() {
			c := node.Child(j)
			if kindOf(kinds, c) == "class_heritage" {
				for k := range c.ChildCount() {
					heritage := c.Child(k)
					if kindOf(kinds, heritage) == "implements_clause" {
						for l := range heritage.ChildCount() {
							t := heritage.Child(l)
							if kindOf(kinds, t) == "type_identifier" {
								f.Relations = append(f.Relations, facts.Relation{
									Kind:   facts.RelImplements,
									Target: nodeText(t, src),
								})
							}
						}
					}
				}
			}
		}

		classBody := findChildByKind(kinds, node, "class_body")
		classIdentity := tsSymbolIdentity(ctx, symbolName)
		classifySymbol(kinds, &f, symbolName, classBody, ctx, facts.SymbolClass)
		if names := classDecoratorNames(kinds, node, src); names != "" {
			f.Props["decorators"] = names
		}
		ctx.addSpan(node, f)
		result = append(result, f)

		// TypeORM: a class decorated @Entity is a table. The storage fact is a COMPANION
		// to the symbol above, as in Kotlin/Room and Java/JPA — the class keeps its own
		// symbol fact.
		if ctx.orms.typeORM {
			if sf := typeORMEntityStorage(kinds, node, src, symbolName, relFile, dir,
				int(node.StartPosition().Row)+1); sf != nil {
				result = append(result, *sf)
			}
		}

		// NestJS/InversifyJS: a class decorated @Controller declares server routes.
		// Companion facts in the same sense as the @Entity storage above — the class
		// keeps its symbol, and each verb-decorated method gains a route. Skipped for
		// test files: an e2e fixture's controller would otherwise mint server routes
		// that no production client calls, i.e. false unused-route findings (the
		// counterpart to the v141 client-side gate).
		if !facts.IsTestPath(relFile) {
			result = append(result, decoratorRouteFacts(kinds, node, classBody, src, relFile, dir)...)
		}

		// Extract class methods
		if classBody != nil {
			seenMembers := map[string]bool{}
			var pendingDecorators []string
			for j := range classBody.ChildCount() {
				member := classBody.Child(j)
				if kindOf(kinds, member) == "decorator" {
					if dn, _ := decoratorNameArgs(kinds, member, src); dn != "" {
						pendingDecorators = append(pendingDecorators, dn)
					}
					continue
				}
				if kindOf(kinds, member) == "comment" || !member.IsNamed() {
					continue
				}
				memberDecorators := append(pendingDecorators, ownDecoratorNames(kinds, member, src)...)
				pendingDecorators = nil
				if kindOf(kinds, member) != "method_definition" && kindOf(kinds, member) != "public_field_definition" {
					continue
				}
				methodName := findChildByKind(kinds, member, "property_identifier")
				if methodName == nil {
					methodName = findChildByKind(kinds, member, "identifier")
				}
				if methodName == nil {
					continue
				}
				mName := nodeText(methodName, src)
				// A `#`-prefixed member is private to the class in the language's
				// own sense and has no callers to measure. A constructor does: it
				// runs on every instantiation, and what it calls is the difference
				// between a class that builds itself and one that fetches. Skipping
				// both together left "nothing may be fetched from a constructor"
				// with no fact to stand on.
				if strings.HasPrefix(mName, "#") {
					continue
				}
				isPrivate := false
				isReadonly := false
				for k := range member.ChildCount() {
					c := member.Child(k)
					ck := kindOf(kinds, c)
					if ck == "accessibility_modifier" && nodeText(c, src) == "private" {
						isPrivate = true
					}
					if ck == "readonly" || nodeText(c, src) == "readonly" {
						isReadonly = true
					}
				}
				dataField := kindOf(kinds, member) == "public_field_definition" && !classFieldIsFunctionValued(kinds, member)
				mRels := []facts.Relation{
					{Kind: facts.RelDeclares, Target: dir},
					{Kind: facts.RelDeclares, Target: classIdentity, TargetFile: relFile},
				}
				callRels, m := collectCallsWithMetrics(kinds, member, src, dir, symbolName, ctx, classIdentity+"."+mName, mName)
				mRels = append(mRels, callRels...)
				kind := facts.SymbolMethod
				if dataField {
					if isReadonly {
						kind = facts.SymbolConstant
					} else {
						kind = facts.SymbolVariable
					}
				}
				mProps := map[string]any{
					"symbol_kind": kind,
					"exported":    isExported && !isPrivate,
					"language":    "typescript",
					"receiver":    symbolName,
				}
				if names := decoratorSetProp(memberDecorators); names != "" {
					mProps["decorators"] = names
				}
				if !dataField {
					if takes, ok := declaresParameters(kinds, member); ok {
						mProps["takes_parameters"] = takes
					}
				}
				if isGetterDefinition(kinds, member) {
					mProps["symbol_kind"] = facts.SymbolGetter
					mProps["getter_calls"] = countCallRelations(callRels)
				}
				if stimulusStaticField(kinds, member, mName, relFile) {
					mProps["framework"] = "stimulus"
					mProps["stimulus_static"] = mName
				}
				if !dataField {
					applyTSMetrics(mProps, m)
				}
				seenMembers[mName] = true
				endLine := declEndLine(member)
				// A method's following semicolon is a class element of its own.
				if kindOf(kinds, member) == "public_field_definition" {
					endLine = endThroughSemicolon(member, endLine)
				}
				ctx.addSpan(member, facts.Fact{Name: classIdentity + "." + mName, Line: int(member.StartPosition().Row) + 1})
				result = append(result, facts.Fact{
					Kind:      facts.KindSymbol,
					Name:      classIdentity + "." + mName,
					File:      relFile,
					Line:      int(member.StartPosition().Row) + 1,
					EndLine:   endLine,
					Props:     mProps,
					Relations: mRels,
				})
			}
			result = append(result, constructorParameterPropertyFacts(kinds, classBody, src, ctx, symbolName, classIdentity, isExported, seenMembers)...)
		}

	case "expression_statement":
		// CommonJS export assignment: `exports.name = function` /
		// `module.exports.name = function`. None of the declaration-shaped cases
		// fire in a classic Node file, so a CommonJS module's whole public
		// surface was invisible — an Express controller written as
		// `exports.index = function(req, res)` emitted nothing at all. Only the
		// member-assignment-of-a-function shape emits a symbol; a plain value,
		// a re-exported identifier, or a whole-object `module.exports = {…}`
		// carries no declaration this pass can name without guessing.
		assign := findChildByKind(kinds, node, "assignment_expression")
		if assign == nil {
			break
		}
		left := assign.ChildByFieldName("left")
		binding := commonJSExportTargetBinding(kinds, left, src)
		if binding == "" || ctx.commonJS.shadowed(binding) {
			break
		}
		name := commonJSExportName(kinds, left, src)
		if name == "" {
			break
		}
		if right := assign.ChildByFieldName("right"); right != nil {
			switch kindOf(kinds, right) {
			case "function_expression", "arrow_function", "generator_function":
				result = append(result, e.funcSymbol(kinds, node, right, ctx, name, true))
			}
		}

	case "interface_declaration":
		if name := findChildByKind(kinds, node, "type_identifier"); name != nil {
			result = append(result, e.simpleSymbol(node, ctx, nodeText(name, src), facts.SymbolInterface, isExported))
		}

	case "type_alias_declaration":
		if name := findChildByKind(kinds, node, "type_identifier"); name != nil {
			result = append(result, e.simpleSymbol(node, ctx, nodeText(name, src), facts.SymbolType, isExported))
		}

	case "enum_declaration":
		name := findChildByKind(kinds, node, "identifier")
		if name == nil {
			name = findChildByKind(kinds, node, "type_identifier")
		}
		if name != nil {
			result = append(result, e.simpleSymbol(node, ctx, nodeText(name, src), facts.SymbolEnum, isExported))
		}

	case "internal_module", "module":
		// TypeScript `namespace X {}` / `module X {}`.
		name := findChildByKind(kinds, node, "identifier")
		if name == nil {
			name = findChildByKind(kinds, node, "nested_identifier")
		}
		if name != nil {
			result = append(result, e.simpleSymbol(node, ctx, nodeText(name, src), "namespace", isExported))
		}

	case "lexical_declaration", "variable_declaration":
		// A statement declaring one name closes its symbol; otherwise each
		// declarator closes its own.
		children := allChildren(node)
		declarators := 0
		for _, child := range children {
			if kindOf(kinds, &child) == "variable_declarator" {
				declarators++
			}
		}
		for _, child := range children {
			decl := &child
			if kindOf(kinds, decl) != "variable_declarator" {
				continue
			}
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				nameNode = findChildByKind(kinds, decl, "identifier")
			}
			if nameNode == nil {
				continue
			}
			extent := decl
			if declarators == 1 {
				extent = node
			}
			endLine := declEndLine(extent)
			if kindOf(kinds, nameNode) != "identifier" {
				for _, symbolName := range bindingNamesFromPattern(kinds, nameNode, src) {
					if symbolName == "" {
						continue
					}
					ctx.addSpan(extent, facts.Fact{Name: tsSymbolIdentity(ctx, symbolName), Line: int(node.StartPosition().Row) + 1})
					result = append(result, facts.Fact{
						Kind:    facts.KindSymbol,
						Name:    tsSymbolIdentity(ctx, symbolName),
						File:    relFile,
						Line:    int(node.StartPosition().Row) + 1,
						EndLine: endLine,
						Props: map[string]any{
							"symbol_kind": facts.SymbolVariable,
							"exported":    isExported,
							"language":    "typescript",
						},
						Relations: []facts.Relation{{Kind: facts.RelDeclares, Target: dir}},
					})
				}
				continue
			}
			name := nameNode
			symbolName := nodeText(name, src)

			// Determine the value node and the symbol kind. Arrow functions and
			// memo/forwardRef-wrapped values are functions/components; everything
			// else is a plain variable.
			symbolKind := facts.SymbolVariable
			var body *sitter.Node
			if v := findChildByKind(kinds, decl, "arrow_function"); v != nil {
				symbolKind = facts.SymbolFunc
				body = v
			} else if call := findChildByKind(kinds, decl, "call_expression"); call != nil && isKnownFunctionValueCall(kinds, call, src, ctx) {
				symbolKind = facts.SymbolFunc
				body = call
			}

			vRels := []facts.Relation{{Kind: facts.RelDeclares, Target: dir}}
			var vMetrics *tsBodyMetrics
			if body != nil {
				callRels, m := collectCallsWithMetrics(kinds, body, src, dir, "", ctx, tsSymbolIdentity(ctx, symbolName), symbolName)
				vRels = append(vRels, callRels...)
				vMetrics = m
			}
			f := facts.Fact{
				Kind:    facts.KindSymbol,
				Name:    tsSymbolIdentity(ctx, symbolName),
				File:    relFile,
				Line:    int(node.StartPosition().Row) + 1,
				EndLine: endLine,
				Props: map[string]any{
					"symbol_kind": symbolKind,
					"exported":    isExported,
					"language":    "typescript",
				},
				Relations: vRels,
			}
			if symbolKind == facts.SymbolFunc {
				if takes, ok := declaresParameters(kinds, decl); ok {
					f.Props["takes_parameters"] = takes
				}
				applyTSMetrics(f.Props, vMetrics)
			}
			classifySymbol(kinds, &f, symbolName, body, ctx, symbolKind)
			ctx.addSpan(extent, f)
			result = append(result, f)

			// Drizzle: `export const orders = pgTable("orders", {...})` is a table. The
			// call_expression is already in hand above — it simply fails isComponentWrapper.
			if ctx.orms.drizzle {
				if call := findChildByKind(kinds, decl, "call_expression"); call != nil {
					if sf := drizzleTableStorage(kinds, call, src, symbolName, relFile, dir,
						int(decl.StartPosition().Row)+1); sf != nil {
						result = append(result, *sf)
					}
				}
			}
		}
	}

	return result
}

// qualifyImplements rewrites implements targets through import bindings, and
// same-file declarations, so graphsession resolves `implements TrackerStorage`
// to `src/core.TrackerStorage` instead of the bare local name.
func qualifyImplements(ff []facts.Fact, importMap map[string]string, dir string) {
	declared := map[string]string{}
	for _, f := range ff {
		if f.Kind != facts.KindSymbol {
			continue
		}
		short := f.Name
		if i := strings.LastIndexByte(short, '.'); i >= 0 {
			short = short[i+1:]
		}
		if _, exists := declared[short]; exists {
			declared[short] = ""
			continue
		}
		declared[short] = f.Name
	}
	for i := range ff {
		for j, r := range ff[i].Relations {
			if r.Kind != facts.RelImplements || strings.Contains(r.Target, ".") {
				continue
			}
			if canon := importMap[r.Target]; canon != "" {
				ff[i].Relations[j].Target = canon
				continue
			}
			if canon := declared[r.Target]; canon != "" {
				ff[i].Relations[j].Target = canon
				continue
			}
			ff[i].Relations[j].Target = dir + "." + r.Target
		}
	}
}

// funcSymbol builds a function/component symbol fact. declNode supplies the source
// location; body is walked for outgoing calls and JSX-based classification.
// commonJSExportName returns the exported member name when left is the
// `exports.<name>` or `module.exports.<name>` shape, and "" for every other
// assignment target — including bare `module.exports`, whose assigned value
// has no member name to carry.
func commonJSExportName(kinds *tsutil.KindTable, left *sitter.Node, src []byte) string {
	if left == nil || kindOf(kinds, left) != "member_expression" {
		return ""
	}
	prop := left.ChildByFieldName("property")
	if prop == nil || kindOf(kinds, prop) != "property_identifier" {
		return ""
	}
	obj := left.ChildByFieldName("object")
	if obj == nil {
		return ""
	}
	if kindOf(kinds, obj) == "identifier" && nodeText(obj, src) == "exports" {
		return nodeText(prop, src)
	}
	if kindOf(kinds, obj) == "member_expression" {
		inner := obj.ChildByFieldName("object")
		innerProp := obj.ChildByFieldName("property")
		if inner != nil && kindOf(kinds, inner) == "identifier" && nodeText(inner, src) == "module" &&
			innerProp != nil && nodeText(innerProp, src) == "exports" {
			return nodeText(prop, src)
		}
	}
	return ""
}

func (e *TSExtractor) valueSymbol(kinds *tsutil.KindTable, declNode, body *sitter.Node, ctx *extractCtx, name string, exported bool) facts.Fact {
	rels := []facts.Relation{{Kind: facts.RelDeclares, Target: ctx.dir}}
	callRels, _ := collectCallsWithMetrics(kinds, body, ctx.src, ctx.dir, "", ctx, tsSymbolIdentity(ctx, name), name)
	rels = append(rels, callRels...)
	f := facts.Fact{
		Kind:    facts.KindSymbol,
		Name:    tsSymbolIdentity(ctx, name),
		File:    ctx.relFile,
		Line:    int(declNode.StartPosition().Row) + 1,
		EndLine: declEndLine(declNode),
		Props: map[string]any{
			"symbol_kind": facts.SymbolVariable,
			"exported":    exported,
			"language":    "typescript",
		},
		Relations: rels,
	}
	classifySymbol(kinds, &f, name, body, ctx, facts.SymbolVariable)
	ctx.addSpan(declNode, f)
	return f
}

type namedImportOrigin struct {
	specifier string
	export    string
}

func collectImportOrigins(kinds *tsutil.KindTable, root *sitter.Node, src []byte) (map[string]namedImportOrigin, map[string]string) {
	named := make(map[string]namedImportOrigin)
	ns := make(map[string]string)
	if root == nil {
		return named, ns
	}
	for i := range root.ChildCount() {
		child := root.Child(i)
		if kindOf(kinds, child) != "import_statement" {
			continue
		}
		if importStatementIsTypeOnly(kinds, child, src) {
			continue
		}
		source := findChildByKind(kinds, child, "string")
		if source == nil {
			continue
		}
		specifier := strings.Trim(nodeText(source, src), `"'`)
		clause := findChildByKind(kinds, child, "import_clause")
		if clause == nil {
			continue
		}
		if nsimp := findChildByKind(kinds, clause, "namespace_import"); nsimp != nil {
			if id := findChildByKind(kinds, nsimp, "identifier"); id != nil {
				ns[nodeText(id, src)] = specifier
			}
		}
		for j := range clause.ChildCount() {
			c := clause.Child(j)
			if kindOf(kinds, c) != "identifier" {
				continue
			}
			local := nodeText(c, src)
			if local != "" {
				named[local] = namedImportOrigin{specifier: specifier, export: "default"}
			}
		}
		namedClause := findChildByKind(kinds, clause, "named_imports")
		if namedClause == nil {
			continue
		}
		for j := range namedClause.ChildCount() {
			spec := namedClause.Child(j)
			if kindOf(kinds, spec) != "import_specifier" {
				continue
			}
			if importSpecifierIsTypeOnly(kinds, spec, src) {
				continue
			}
			nameNode := spec.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			exportName := nodeText(nameNode, src)
			local := exportName
			if alias := spec.ChildByFieldName("alias"); alias != nil {
				local = nodeText(alias, src)
			}
			if local != "" {
				named[local] = namedImportOrigin{specifier: specifier, export: exportName}
			}
		}
	}
	return named, ns
}

func collectTypeOnlyImportLocals(kinds *tsutil.KindTable, root *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	if root == nil {
		return out
	}
	for i := range root.ChildCount() {
		stmt := root.Child(i)
		if kindOf(kinds, stmt) != "import_statement" {
			continue
		}
		statementTypeOnly := importStatementIsTypeOnly(kinds, stmt, src)
		clause := findChildByKind(kinds, stmt, "import_clause")
		if clause == nil {
			continue
		}
		for j := range clause.ChildCount() {
			child := clause.Child(j)
			switch kindOf(kinds, child) {
			case "identifier":
				if statementTypeOnly {
					out[nodeText(child, src)] = true
				}
			case "namespace_import":
				if statementTypeOnly {
					if id := findChildByKind(kinds, child, "identifier"); id != nil {
						out[nodeText(id, src)] = true
					}
				}
			case "named_imports":
				for k := range child.ChildCount() {
					spec := child.Child(k)
					if kindOf(kinds, spec) != "import_specifier" || (!statementTypeOnly && !importSpecifierIsTypeOnly(kinds, spec, src)) {
						continue
					}
					local := spec.ChildByFieldName("alias")
					if local == nil {
						local = spec.ChildByFieldName("name")
					}
					if local != nil {
						out[nodeText(local, src)] = true
					}
				}
			}
		}
	}
	return out
}

func importStatementIsTypeOnly(kinds *tsutil.KindTable, stmt *sitter.Node, src []byte) bool {
	if stmt == nil {
		return false
	}
	for i := range stmt.ChildCount() {
		ch := stmt.Child(i)
		if kindOf(kinds, ch) == "import_clause" {
			break
		}
		if nodeText(ch, src) == "type" {
			return true
		}
	}
	return false
}

func importSpecifierIsTypeOnly(kinds *tsutil.KindTable, spec *sitter.Node, src []byte) bool {
	if spec == nil {
		return false
	}
	for i := range spec.ChildCount() {
		ch := spec.Child(i)
		if kindOf(kinds, ch) == "identifier" {
			break
		}
		if nodeText(ch, src) == "type" {
			return true
		}
	}
	return false
}

func isNuxtAppSpecifier(spec string) bool {
	switch spec {
	case "#app", "#imports", "nuxt/app":
		return true
	}
	return strings.HasPrefix(spec, "#app/") || strings.HasPrefix(spec, "#imports/")
}

func isNuxtAppPluginExport(export string) bool {
	return export == "defineNuxtPlugin" || export == "definePayloadPlugin"
}

func isH3Specifier(spec string) bool {
	return spec == "h3" || strings.HasPrefix(spec, "h3/")
}

func isH3LazyEventHandlerExport(export string) bool {
	return export == "lazyEventHandler" || export == "defineLazyEventHandler"
}

func isH3LazyEventHandlerOrigin(origin namedImportOrigin, local string) bool {
	if !isH3Specifier(origin.specifier) {
		return false
	}
	if isH3LazyEventHandlerExport(origin.export) {
		return true
	}
	return origin.export == "default" && isH3LazyEventHandlerExport(local)
}

func isNuxtAutoImportedPluginFactory(name string, ctx *extractCtx) bool {
	if ctx == nil || !ctx.isNuxt || !isNuxtAppPluginExport(name) {
		return false
	}
	if ctx.localNames[name] {
		return false
	}
	return true
}

func isEmberEngineRoutesSpecifier(spec string) bool {
	spec = strings.TrimSuffix(strings.TrimSuffix(spec, ".js"), ".ts")
	return spec == "ember-engines/routes"
}

func isEmberEngineBuildRoutesOrigin(origin namedImportOrigin) bool {
	if !isEmberEngineRoutesSpecifier(origin.specifier) {
		return false
	}
	return origin.export == "default" || origin.export == "buildRoutes"
}

func isKnownFunctionValueCall(kinds *tsutil.KindTable, call *sitter.Node, src []byte, ctx *extractCtx) bool {
	if isComponentWrapper(kinds, call, src) {
		return true
	}
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return false
	}
	name := ""
	switch kindOf(kinds, fn) {
	case "identifier":
		name = nodeText(fn, src)
		if ctx != nil {
			if origin, ok := ctx.namedImports[name]; ok {
				if isNuxtAppSpecifier(origin.specifier) && isNuxtAppPluginExport(origin.export) {
					return true
				}
				if isEmberEngineBuildRoutesOrigin(origin) {
					return true
				}
				if isH3LazyEventHandlerOrigin(origin, name) {
					return true
				}
			} else if isNuxtAutoImportedPluginFactory(name, ctx) {
				return true
			}
		}
	case "member_expression":
		if prop := fn.ChildByFieldName("property"); prop != nil {
			name = nodeText(prop, src)
		}
		if ctx != nil {
			obj := fn.ChildByFieldName("object")
			if obj != nil && kindOf(kinds, obj) == "identifier" {
				nsName := nodeText(obj, src)
				if spec, ok := ctx.nsImports[nsName]; ok {
					if isNuxtAppSpecifier(spec) && isNuxtAppPluginExport(name) {
						return true
					}
					if isEmberEngineRoutesSpecifier(spec) && (name == "default" || name == "buildRoutes") {
						return true
					}
					if isH3Specifier(spec) && isH3LazyEventHandlerExport(name) {
						return true
					}
				}
			}
		}
	}
	switch name {
	case "defineEventHandler", "defineComponent", "defineNuxtComponent", "defineNitroPlugin", "modifier", "helper":
		return true
	}
	return false
}

func (e *TSExtractor) funcSymbol(kinds *tsutil.KindTable, declNode, body *sitter.Node, ctx *extractCtx, name string, exported bool) facts.Fact {
	rels := []facts.Relation{{Kind: facts.RelDeclares, Target: ctx.dir}}
	callRels, m := collectCallsWithMetrics(kinds, body, ctx.src, ctx.dir, "", ctx, tsSymbolIdentity(ctx, name), name)
	rels = append(rels, callRels...)
	f := facts.Fact{
		Kind:    facts.KindSymbol,
		Name:    tsSymbolIdentity(ctx, name),
		File:    ctx.relFile,
		Line:    int(declNode.StartPosition().Row) + 1,
		EndLine: declEndLine(declNode),
		Props: map[string]any{
			"symbol_kind": facts.SymbolFunc,
			"exported":    exported,
			"language":    "typescript",
		},
		Relations: rels,
	}
	if takes, ok := declaresParameters(kinds, declNode); ok {
		f.Props["takes_parameters"] = takes
	}
	applyTSMetrics(f.Props, m)
	classifySymbol(kinds, &f, name, body, ctx, facts.SymbolFunc)
	ctx.addSpan(declNode, f)
	return f
}

// constructorParameterPropertyFacts emits instance members created by TypeScript
// constructor parameter properties (`constructor(private readonly max: number)`).
// A plain parameter with no accessibility or readonly modifier is not a field.
func constructorParameterPropertyFacts(kinds *tsutil.KindTable, classBody *sitter.Node, src []byte, ctx *extractCtx, className, classIdentity string, classExported bool, seen map[string]bool) []facts.Fact {
	if classBody == nil {
		return nil
	}
	dir, relFile := ctx.dir, ctx.relFile
	var out []facts.Fact
	for j := range classBody.ChildCount() {
		member := classBody.Child(j)
		if kindOf(kinds, member) != "method_definition" {
			continue
		}
		nameNode := findChildByKind(kinds, member, "property_identifier")
		if nameNode == nil {
			nameNode = findChildByKind(kinds, member, "identifier")
		}
		if nameNode == nil || nodeText(nameNode, src) != "constructor" {
			continue
		}
		params := findChildByKind(kinds, member, "formal_parameters")
		if params == nil {
			continue
		}
		for i := range params.ChildCount() {
			p := params.Child(i)
			pk := kindOf(kinds, p)
			if pk != "required_parameter" && pk != "optional_parameter" {
				continue
			}
			name, isPrivate, isReadonly, ok := tsConstructorParameterProperty(kinds, p, src)
			if !ok || name == "" || strings.HasPrefix(name, "#") {
				continue
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			ctx.addSpan(p, facts.Fact{Name: classIdentity + "." + name, Line: int(p.StartPosition().Row) + 1})
			kind := facts.SymbolVariable
			if isReadonly {
				kind = facts.SymbolConstant
			}
			out = append(out, facts.Fact{
				Kind:    facts.KindSymbol,
				Name:    classIdentity + "." + name,
				File:    relFile,
				Line:    int(p.StartPosition().Row) + 1,
				EndLine: declEndLine(p),
				Props: map[string]any{
					"symbol_kind": kind,
					"exported":    classExported && !isPrivate,
					"language":    "typescript",
					"receiver":    className,
				},
				Relations: []facts.Relation{
					{Kind: facts.RelDeclares, Target: dir},
					{Kind: facts.RelDeclares, Target: classIdentity, TargetFile: relFile},
				},
			})
		}
	}
	return out
}

func tsConstructorParameterProperty(kinds *tsutil.KindTable, param *sitter.Node, src []byte) (name string, isPrivate, isReadonly, ok bool) {
	if param == nil {
		return "", false, false, false
	}
	hasMod := false
	for i := range param.ChildCount() {
		c := param.Child(i)
		ck := kindOf(kinds, c)
		switch {
		case ck == "accessibility_modifier":
			hasMod = true
			if nodeText(c, src) == "private" {
				isPrivate = true
			}
		case ck == "readonly" || nodeText(c, src) == "readonly":
			hasMod = true
			isReadonly = true
		}
	}
	if !hasMod {
		return "", false, false, false
	}
	pat := param.ChildByFieldName("pattern")
	if pat == nil {
		pat = findChildByKind(kinds, param, "identifier")
	}
	if pat == nil || kindOf(kinds, pat) != "identifier" {
		return "", false, false, false
	}
	return nodeText(pat, src), isPrivate, isReadonly, true
}

func classFieldIsFunctionValued(kinds *tsutil.KindTable, member *sitter.Node) bool {
	if member == nil {
		return false
	}
	val := member.ChildByFieldName("value")
	if val == nil {
		return false
	}
	switch kindOf(kinds, val) {
	case "arrow_function", "function", "function_expression", "generator_function":
		return true
	}
	return false
}

// simpleSymbol builds a declaration-only symbol fact (interface, type, enum, namespace).
func (e *TSExtractor) simpleSymbol(node *sitter.Node, ctx *extractCtx, name, kind string, exported bool) facts.Fact {
	f := facts.Fact{
		Kind:    facts.KindSymbol,
		Name:    tsSymbolIdentity(ctx, name),
		File:    ctx.relFile,
		Line:    int(node.StartPosition().Row) + 1,
		EndLine: declEndLine(node),
		Props: map[string]any{
			"symbol_kind": kind,
			"exported":    exported,
			"language":    "typescript",
		},
		Relations: []facts.Relation{{Kind: facts.RelDeclares, Target: ctx.dir}},
	}
	ctx.addSpan(node, f)
	return f
}

// detectRoute checks if a file path corresponds to a Next.js route.
func detectRoute(relFile string) *facts.Fact {
	// Next.js App Router: app/**/page.tsx, app/**/route.tsx
	// Next.js Pages Router: pages/**/*.tsx

	parts := strings.Split(filepath.ToSlash(relFile), "/")

	// App Router
	for i, p := range parts {
		if p == "app" && i < len(parts)-1 {
			fileName := parts[len(parts)-1]
			baseName := strings.TrimSuffix(strings.TrimSuffix(fileName, ".tsx"), ".ts")

			if baseName == "page" || baseName == "route" || baseName == "layout" || baseName == "loading" || baseName == "error" {
				// Strip Next.js route groups — directory segments wrapped in ()
				// that act as layout organizers without affecting the URL.
				// e.g. (standard), (client-data), (header) → removed from path.
				segParts := parts[i+1 : len(parts)-1]
				urlParts := make([]string, 0, len(segParts))
				for _, seg := range segParts {
					if len(seg) >= 2 && seg[0] == '(' && seg[len(seg)-1] == ')' {
						continue // route group — not part of the URL
					}
					urlParts = append(urlParts, seg)
				}

				routePath := "/" + strings.Join(urlParts, "/")
				if routePath == "/" {
					routePath = "/"
				}

				method := "GET"
				if baseName == "route" {
					method = "ALL" // API route handler
				}

				return &facts.Fact{
					Kind: facts.KindRoute,
					Name: routePath,
					File: relFile,
					Line: 1,
					Props: map[string]any{
						"method":    method,
						"type":      baseName,
						"router":    "app",
						"language":  "typescript",
						"framework": "nextjs",
					},
				}
			}
		}
	}

	// Pages Router
	for i, p := range parts {
		if p == "pages" && i < len(parts)-1 {
			remaining := parts[i+1:]
			fileName := remaining[len(remaining)-1]
			baseName := strings.TrimSuffix(strings.TrimSuffix(fileName, ".tsx"), ".ts")

			// Skip _app, _document, _error
			if strings.HasPrefix(baseName, "_") {
				return nil
			}

			routeParts := make([]string, 0, len(remaining))
			for j, rp := range remaining {
				if j == len(remaining)-1 {
					if baseName != "index" {
						routeParts = append(routeParts, baseName)
					}
				} else {
					routeParts = append(routeParts, rp)
				}
			}

			routePath := "/" + strings.Join(routeParts, "/")

			// Detect API routes
			isAPI := len(remaining) > 0 && remaining[0] == "api"
			method := "GET"
			if isAPI {
				method = "ALL"
			}

			return &facts.Fact{
				Kind: facts.KindRoute,
				Name: routePath,
				File: relFile,
				Line: 1,
				Props: map[string]any{
					"method":    method,
					"type":      "page",
					"router":    "pages",
					"language":  "typescript",
					"framework": "nextjs",
				},
			}
		}
	}

	return nil
}

// detectNextJS checks if the repository is a Next.js project.
// It searches the TypeScript root directory (which may be a subdirectory in a
// monorepo) for next.config.* files or a package.json with a "next" dependency.
func detectNextJS(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) bool {
	inputScope := inputscope.First(inputScopes)
	tsRoot, _ := findTSRoot(ctx, repoPath, inputScope)
	return detectNextJSAt(ctx, tsRoot, inputScope) || (tsRoot != repoPath && detectNextJSAt(ctx, repoPath, inputScope))
}

// collectPackageNames maps each directory holding a package.json to the package
// name it declares. Read off-glob (package.json is not a TypeScript file), the
// same way tsconfig aliases and ORM flags already are.
// collectPackageNames maps each directory that declares an npm package to its name,
// read from the "name" field of the package.json it contains.
//
// It WALKS THE REPO ITSELF rather than consuming the engine's ignore-glob-filtered file
// list, following the precedent set by the OpenAPI and Symfony-config extractors: the
// globs exist to suppress config/data noise, not to hide architecturally meaningful
// files. That distinction is load-bearing here. A config that ignores "**/*.json" — a
// reasonable thing to write, and what the bundled mcp-arch.yaml does — removed every
// package.json from the file list, so this returned nothing, no module carried a
// package_name, and the cross-repo linker's own-@scope guard silently could not fire. A
// repo importing a sibling package it publishes itself was then reported as depending
// on whatever other repo happened to be labelled like the scope.
//
// The failure was invisible in two directions at once: nothing errored, and the golden
// fixtures kept passing because they build their engine from config.Default(), which has
// no such glob. Reading the file directly removes the config's ability to break the
// guard at all.
//
// Because the globs no longer apply, every directory that must not be descended into is
// named here instead — tsSkipDirs (shared with the alias-root walk) plus dot-directories
// and testdata. node_modules is the critical one: a dependency's package.json would
// otherwise be read as if the repo published it.
func collectPackageNames(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) map[string]string {
	inputScope := inputscope.First(inputScopes)
	out := map[string]string{}
	for _, e := range sharedDiscoveryEntries(ctx, repoPath, inputScope) {
		if e.isDir || e.name != "package.json" {
			continue
		}
		data, err := overlayReadFile(ctx, e.path, inputScope)
		if err != nil {
			continue
		}
		var pkg struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &pkg); err != nil || pkg.Name == "" {
			continue
		}
		rel, err := filepath.Rel(repoPath, filepath.Dir(e.path)) //factpath:host
		if err != nil {
			continue
		}
		out[factpath.Slash(rel)] = pkg.Name
	}
	return out
}

func invertPackageNames(dirToName map[string]string) map[string]string {
	out := map[string]string{}
	for dir, name := range dirToName {
		if name == "" {
			continue
		}
		out[name] = dir
	}
	return out
}

// packageExportSource is one decoded package.json the alias walk found, kept in
// walk order because applyParsedExports lets the first declaration of a
// specifier win. The walk and the parse are separated so one traversal can
// serve several known-file sets: the aliases a caller gets still come from the
// existing reader applied to that caller's own set, not from a reconciliation
// of two sets that were each resolved somewhere else.
type packageExportSource struct {
	dir     string
	name    string
	main    string
	types   string
	typings string
	module  string
	exports json.RawMessage
}

// collectPackageExportSources performs the package.json traversal behind
// collectPackageAliases without resolving any of it against a known-file set.
func collectPackageExportSources(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) []packageExportSource {
	inputScope := inputscope.First(inputScopes)
	var out []packageExportSource
	for _, e := range sharedDiscoveryEntries(ctx, repoPath, inputScope) {
		if e.isDir || e.name != "package.json" {
			continue
		}
		data, err := overlayReadFile(ctx, e.path, inputScope)
		if err != nil {
			continue
		}
		var pkg struct {
			Name    string          `json:"name"`
			Main    string          `json:"main"`
			Types   string          `json:"types"`
			Typings string          `json:"typings"`
			Module  string          `json:"module"`
			Exports json.RawMessage `json:"exports"`
		}
		if err := json.Unmarshal(data, &pkg); err != nil || pkg.Name == "" {
			continue
		}
		rel, err := filepath.Rel(repoPath, filepath.Dir(e.path)) //factpath:host
		if err != nil {
			continue
		}
		pkgDir := factpath.Slash(rel)
		if pkgDir == "." {
			pkgDir = ""
		}
		out = append(out, packageExportSource{dir: pkgDir, name: pkg.Name, main: pkg.Main, types: pkg.Types, typings: pkg.Typings, module: pkg.Module, exports: pkg.Exports})
	}
	return out
}

// aliasesFromExportSources resolves already-walked package.json declarations
// against one known-file set, in the order the walk produced them.
func aliasesFromExportSources(sources []packageExportSource, knownFiles map[string]bool) map[string]tsAlias {
	out := map[string]tsAlias{}
	for _, src := range sources {
		applyParsedExports(out, parsePackageJSONExports(src.name, src.dir, src.types, src.typings, src.module, src.main, src.exports, knownFiles))
	}
	return out
}

// collectPackageAliases maps each published package name to the repo-relative
// entry file its package.json names. Workspace specifiers such as
// `import { x } from '@onyx/contracts'` have no tsconfig `paths` entry in some
// packages (Expo/mobile, Bundler resolution); without this map they stay
// external and the import edge never binds to the file that exists in-tree.
func collectPackageAliases(ctx context.Context, repoPath string, knownFiles map[string]bool, inputScopes ...*inputscope.Scope) map[string]tsAlias {
	return aliasesFromExportSources(collectPackageExportSources(ctx, repoPath, inputScopes...), knownFiles)
}

// mergePackageAliases copies package.json name aliases then overlays tsconfig
// `paths`, so an explicit paths entry wins for the same specifier.
func mergePackageAliases(tsconfig, packages map[string]tsAlias) map[string]tsAlias {
	if len(packages) == 0 {
		return tsconfig
	}
	out := make(map[string]tsAlias, len(tsconfig)+len(packages))
	for k, v := range packages {
		out[k] = v
	}
	for k, v := range tsconfig {
		out[k] = v
	}
	return out
}

// nearestPackageName returns the package name declared by the closest ancestor
// (or self) of dir, or "" if none — the npm resolution rule, so a file under
// packages/api/src belongs to packages/api's package.
func nearestPackageName(pkgNames map[string]string, dir string) string {
	for d := filepath.ToSlash(dir); ; {
		if name, ok := pkgNames[d]; ok {
			return name
		}
		i := strings.LastIndexByte(d, '/')
		if i < 0 {
			if d == "." {
				return ""
			}
			d = "."
			continue
		}
		d = d[:i]
	}
}

func detectNextJSAt(ctx context.Context, dir string, inputScopes ...
// Check next.config.* at this directory level
*inputscope.Scope) bool {
	inputScope := inputscope.First(inputScopes)

	for _, name := range []string{"next.config.js", "next.config.mjs", "next.config.ts"} {
		if _, err := overlayStat(ctx, filepath.Join(dir, name), inputScope); err == nil {
			return true
		}
	}

	// Check package.json for next dependency
	data, err := overlayReadFile(ctx, filepath.Join(dir, "package.json"), inputScope)
	if err != nil {
		return false
	}
	var pkg map[string]any
	if err := json.Unmarshal(data, &pkg); err != nil {
		return false
	}
	for _, key := range []string{"dependencies", "devDependencies"} {
		if deps, ok := pkg[key].(map[string]any); ok {
			if _, ok := deps["next"]; ok {
				return true
			}
		}
	}
	return false
}

func isTypeScriptFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".ts" || ext == ".tsx" || ext == ".mts" || ext == ".cts" || ext == ".vue" || ext == ".js" || ext == ".jsx" || ext == ".mjs" || ext == ".cjs" ||
		ext == ".svelte" || ext == ".gts" || ext == ".gjs" || ext == ".hbs" || ext == ".graphql" || ext == ".gql"
}

// minifiedLineThreshold is the line length above which a file is treated as
// minified/generated. Hand-written source effectively never has a single line
// this long; bundlers, minifiers, and embedded data blobs routinely produce
// lines of tens of thousands of characters on one line.
const minifiedLineThreshold = 2000

// isMinifiedSource reports whether content looks like a minified or bundled
// artifact rather than hand-written source. A single over-length comment or
// string literal in an otherwise ordinary module is not enough: those lines are
// data. A line whose remaining *code* (outside comments and string/template
// contents) still exceeds minifiedLineThreshold is a bundle. A tiny file whose
// only lines are over-length is also treated as bundled, covering the
// one-statement vendor chunk that is nothing but a string assignment.
func isMinifiedSource(content []byte) bool {
	lines := 1
	col := 0
	codeCol := 0
	longAny := false
	inLineComment := false
	inBlockComment := false
	var str byte
	esc := false
	n := len(content)
	flush := func() bool {
		if col > minifiedLineThreshold {
			longAny = true
			if codeCol > minifiedLineThreshold {
				return true
			}
		}
		col = 0
		codeCol = 0
		return false
	}
	for i := 0; i < n; i++ {
		b := content[i]
		if inLineComment {
			if b == '\n' {
				inLineComment = false
				lines++
				if flush() {
					return true
				}
			}
			continue
		}
		if inBlockComment {
			if b == '\n' {
				lines++
				if flush() {
					return true
				}
				continue
			}
			if b == '*' && i+1 < n && content[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if str != 0 {
			col++
			if esc {
				esc = false
				continue
			}
			if b == '\\' && str != '`' {
				esc = true
				continue
			}
			if b == '\n' {
				lines++
				if flush() {
					return true
				}
				if str != '`' {
					str = 0
				}
				continue
			}
			if b == str {
				str = 0
			}
			continue
		}
		if b == '/' && i+1 < n {
			switch content[i+1] {
			case '/':
				inLineComment = true
				i++
				continue
			case '*':
				inBlockComment = true
				i++
				continue
			}
		}
		if b == '"' || b == '\'' || b == '`' {
			str = b
			col++
			codeCol++
			continue
		}
		if b == '\n' {
			lines++
			if flush() {
				return true
			}
			continue
		}
		col++
		codeCol++
	}
	if col > minifiedLineThreshold {
		longAny = true
		if codeCol > minifiedLineThreshold {
			return true
		}
	}
	return longAny && lines <= 1
}

// OwnsFile implements plugin.FileOwner for incremental caching.
// OwnsFile includes .html, because an Angular component's references live in its
// template and a template edit must re-run this extractor. The contract permits a
// superset — over-inclusion only reduces cache reuse — and a .html file in a
// non-Angular repository is read by nothing, so the only cost is a cache key that
// notices a page changing.
func (e *TSExtractor) OwnsFile(relFile string) bool {
	return isTypeScriptFile(relFile) || isAngularTemplateFile(relFile)
}

// OwnsModuleCandidate answers the narrower question behind OwnsFile's superset:
// which files can carry a TypeScript module. Only parsed sources can. Every
// directory module this extractor emits is seeded from a parsed source - from
// tsFiles at ts.go:397, or from the File of a composed router, route or request
// fact, which is itself a parsed source - and a template contributes to none of
// them: it is read at ts.go:351 only to attach members to a component the
// TypeScript already declared. A template therefore moves this extractor's cache
// key, which is why OwnsFile claims it, without being able to move any module.
func (e *TSExtractor) OwnsModuleCandidate(relFile string) bool {
	return isTypeScriptFile(relFile)
}

// ContentInput implements plugin.DeltaInputs. Nested tsconfig/package inputs are
// hashed separately by ConfigInputPaths' own traversal.
func (e *TSExtractor) ContentInput(rel string) bool { return e.OwnsFile(rel) }

// NameSetInput implements plugin.DeltaInputs.
func (e *TSExtractor) NameSetInput() bool { return false }

// isAngularTemplateFile reports whether a path is a candidate component template.
func isAngularTemplateFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".html" || ext == ".htm"
}

// hasChildKind reports whether node has a direct child of the given kind.
func hasChildKind(kinds *tsutil.KindTable, node *sitter.Node, kind string) bool {
	return findChildByKind(kinds, node, kind) != nil
}

// firstDeclChild returns the first named declaration child of an export_statement,
// or nil if the export wraps something else (a value, re-export clause, etc.).
func firstDeclChild(kinds *tsutil.KindTable, node *sitter.Node) *sitter.Node {
	for _, k := range []string{
		"function_declaration", "generator_function_declaration",
		"class_declaration", "abstract_class_declaration",
		"interface_declaration", "type_alias_declaration",
		"lexical_declaration", "variable_declaration",
		"enum_declaration", "internal_module", "module",
	} {
		if c := findChildByKind(kinds, node, k); c != nil {
			return c
		}
	}
	return nil
}

func bindingNamesFromPattern(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	switch kindOf(kinds, n) {
	case "identifier", "shorthand_property_identifier_pattern", "shorthand_property_identifier":
		if t := strings.TrimSpace(nodeText(n, src)); t != "" {
			return []string{t}
		}
	case "array_pattern", "object_pattern", "rest_pattern":
		var names []string
		for i := range n.NamedChildCount() {
			names = append(names, bindingNamesFromPattern(kinds, n.NamedChild(i), src)...)
		}
		return names
	case "assignment_pattern", "object_assignment_pattern":
		left := n.ChildByFieldName("left")
		if left == nil && n.NamedChildCount() > 0 {
			left = n.NamedChild(0)
		}
		return bindingNamesFromPattern(kinds, left, src)
	case "pair_pattern", "pair":
		val := n.ChildByFieldName("value")
		if val == nil && n.NamedChildCount() > 1 {
			val = n.NamedChild(1)
		}
		return bindingNamesFromPattern(kinds, val, src)
	}
	return nil
}

// tsPatternBindingNames collects lexical names from parameters, catch bindings,
// and destructuring patterns (shorthand, rename, default, rest, nested).
func tsPatternBindingNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	switch kindOf(kinds, n) {
	case "required_parameter", "optional_parameter", "rest_parameter", "variable_declarator":
		if p := n.ChildByFieldName("pattern"); p != nil {
			return tsPatternBindingNames(kinds, p, src)
		}
		if p := n.ChildByFieldName("name"); p != nil {
			return tsPatternBindingNames(kinds, p, src)
		}
		var names []string
		for i := range n.NamedChildCount() {
			ch := n.NamedChild(i)
			switch kindOf(kinds, ch) {
			case "identifier", "object_pattern", "array_pattern", "rest_pattern",
				"assignment_pattern", "object_assignment_pattern",
				"shorthand_property_identifier_pattern":
				names = append(names, tsPatternBindingNames(kinds, ch, src)...)
			}
		}
		return names
	case "catch_clause":
		if p := n.ChildByFieldName("parameter"); p != nil {
			return tsPatternBindingNames(kinds, p, src)
		}
		if p := n.ChildByFieldName("name"); p != nil {
			return tsPatternBindingNames(kinds, p, src)
		}
		for i := range n.NamedChildCount() {
			ch := n.NamedChild(i)
			if kindOf(kinds, ch) == "statement_block" {
				continue
			}
			if names := tsPatternBindingNames(kinds, ch, src); len(names) > 0 {
				return names
			}
		}
		return nil
	}
	return bindingNamesFromPattern(kinds, n, src)
}

func tsDeclLexicalNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	kind := kindOf(kinds, n)
	if kind == "export_statement" {
		if inner := firstDeclChild(kinds, n); inner != nil {
			n = inner
			kind = kindOf(kinds, n)
		} else {
			return nil
		}
	}
	switch kind {
	case "function_declaration", "generator_function_declaration", "class_declaration",
		"abstract_class_declaration", "enum_declaration":
		if id := n.ChildByFieldName("name"); id != nil {
			if name := nodeText(id, src); name != "" {
				return []string{name}
			}
		}
	case "lexical_declaration", "variable_declaration":
		var names []string
		for i := range n.NamedChildCount() {
			names = append(names, tsPatternBindingNames(kinds, n.NamedChild(i), src)...)
		}
		return names
	}
	return nil
}

// tsDeclTypeNames collects TypeScript type-space names. Interfaces and type aliases
// occupy the type namespace only; classes and enums occupy both namespaces.
func tsDeclTypeNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	kind := kindOf(kinds, n)
	if kind == "export_statement" {
		if inner := firstDeclChild(kinds, n); inner != nil {
			n = inner
			kind = kindOf(kinds, n)
		} else {
			return nil
		}
	}
	switch kind {
	case "interface_declaration", "type_alias_declaration",
		"class_declaration", "abstract_class_declaration", "enum_declaration":
		if id := n.ChildByFieldName("name"); id != nil {
			if name := nodeText(id, src); name != "" {
				return []string{name}
			}
		}
	}
	return nil
}

func tsBlockLexicalNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	var names []string
	for i := range n.NamedChildCount() {
		names = append(names, tsDeclLexicalNames(kinds, n.NamedChild(i), src)...)
	}
	return names
}

func tsBlockTypeNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	var names []string
	for i := range n.NamedChildCount() {
		names = append(names, tsDeclTypeNames(kinds, n.NamedChild(i), src)...)
	}
	return names
}

type objectImportBinding struct {
	export string
	local  string
}

func objectPatternImportBindings(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []objectImportBinding {
	if n == nil {
		return nil
	}
	var out []objectImportBinding
	switch kindOf(kinds, n) {
	case "object_pattern":
		for i := range n.NamedChildCount() {
			out = append(out, objectPatternImportBindings(kinds, n.NamedChild(i), src)...)
		}
	case "shorthand_property_identifier_pattern", "shorthand_property_identifier":
		name := strings.TrimSpace(nodeText(n, src))
		if name != "" {
			out = append(out, objectImportBinding{export: name, local: name})
		}
	case "pair_pattern", "pair":
		key := n.ChildByFieldName("key")
		if key == nil && n.NamedChildCount() > 0 {
			key = n.NamedChild(0)
		}
		val := n.ChildByFieldName("value")
		if val == nil && n.NamedChildCount() > 1 {
			val = n.NamedChild(1)
		}
		exportName := strings.TrimSpace(nodeText(key, src))
		if exportName == "" || val == nil {
			break
		}
		switch kindOf(kinds, val) {
		case "identifier", "shorthand_property_identifier_pattern", "shorthand_property_identifier":
			local := strings.TrimSpace(nodeText(val, src))
			if local != "" {
				out = append(out, objectImportBinding{export: exportName, local: local})
			}
		}
		// Nested object/array patterns are not proven module-export aliases.
	}
	return out
}

func unwrapAwaitExpr(kinds *tsutil.KindTable, n *sitter.Node) *sitter.Node {
	if n == nil {
		return nil
	}
	if kindOf(kinds, n) != "await_expression" {
		return n
	}
	if arg := n.ChildByFieldName("argument"); arg != nil {
		return arg
	}
	if n.NamedChildCount() > 0 {
		return n.NamedChild(0)
	}
	return n
}

func tsTypeLikeKind(kind string) bool {
	switch kind {
	case "type_annotation", "type_arguments", "type_identifier", "type_query", "generic_type",
		"typeof_type", "predefined_type", "union_type", "intersection_type", "nested_type_identifier",
		"literal_type", "object_type", "array_type", "tuple_type", "function_type", "constructor_type",
		"parenthesized_type", "conditional_type", "template_literal_type", "lookup_type",
		"index_type_query", "readonly_type", "infer_type", "rest_type", "optional_type",
		"flow_maybe_type", "existential_type", "type_predicate":
		return true
	}
	return false
}

// unwrapTSSyntaxExpr peels TypeScript `as`/`satisfies`, parentheses, and non-null
// assertions so a typed `require('./x') as typeof import('./x')` is still a require.
func unwrapTSSyntaxExpr(kinds *tsutil.KindTable, n *sitter.Node) *sitter.Node {
	for n != nil {
		switch kindOf(kinds, n) {
		case "as_expression", "satisfies_expression", "parenthesized_expression", "non_null_expression":
			if inner := n.ChildByFieldName("expression"); inner != nil && inner != n {
				n = inner
				continue
			}
			var next *sitter.Node
			for i := range n.NamedChildCount() {
				c := n.NamedChild(i)
				if c == nil || tsTypeLikeKind(kindOf(kinds, c)) {
					continue
				}
				next = c
				break
			}
			if next == nil || next == n {
				return n
			}
			n = next
		default:
			return n
		}
	}
	return n
}

// literalRequireSpecifier is a string-literal require(...) after syntax unwrap.
func literalRequireSpecifier(kinds *tsutil.KindTable, n *sitter.Node, src []byte) (string, bool) {
	n = unwrapTSSyntaxExpr(kinds, n)
	if n == nil || kindOf(kinds, n) != "call_expression" {
		return "", false
	}
	fn := n.ChildByFieldName("function")
	if fn == nil {
		return "", false
	}
	if kindOf(kinds, fn) != "identifier" || nodeText(fn, src) != "require" {
		return "", false
	}
	return dynamicImportSpecifier(kinds, n, src)
}

// awaitedOrRequireImportSpecifier binds awaited literal import() (existing) and
// literal require(), including typed/parenthesized wrappers. Unawaited import()
// stays unbound.
func awaitedOrRequireImportSpecifier(kinds *tsutil.KindTable, n *sitter.Node, src []byte) (string, bool) {
	n = unwrapTSSyntaxExpr(kinds, n)
	if n == nil {
		return "", false
	}
	if kindOf(kinds, n) == "await_expression" {
		inner := unwrapTSSyntaxExpr(kinds, unwrapAwaitExpr(kinds, n))
		return dynamicImportSpecifier(kinds, inner, src)
	}
	return literalRequireSpecifier(kinds, n, src)
}

// fileSymbolName derives a symbol name from a file path for anonymous default
// exports. Generic Next.js filenames (page, route, layout, …) are disambiguated
// with their parent directory segment, e.g. app/dashboard/page.tsx → "DashboardPage".
func fileSymbolName(relFile string) string {
	base := filepath.Base(relFile)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	switch base {
	case "index", "page", "route", "layout", "loading", "error", "not-found", "template", "default",
		"+page", "+layout", "+error", "+server":
		parent := filepath.Base(factpath.Dir(relFile))
		if parent != "" && parent != "." && parent != string(filepath.Separator) {
			return toPascal(parent) + toPascal(base)
		}
	}
	return toPascal(base)
}

// toPascal converts an arbitrary identifier-ish string into PascalCase, splitting
// on any non-alphanumeric characters (e.g. "my-component" → "MyComponent").
func toPascal(s string) string {
	var b strings.Builder
	upNext := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			if upNext && r >= 'a' && r <= 'z' {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
			upNext = false
		default:
			upNext = true
		}
	}
	return b.String()
}

// collectExportedLocalNames returns locally-declared names exported through
// separate ESM clauses or unconditional CommonJS assignments. CommonJS locals
// keep their source identity; only their exported visibility changes.
func collectExportedLocalNames(kinds *tsutil.KindTable, root *sitter.Node, src []byte, commonJS commonJSBindings) map[string]bool {
	out := make(map[string]bool)
	for i := range root.ChildCount() {
		child := root.Child(i)
		switch kindOf(kinds, child) {
		case "export_statement":
			// export { A, B as C }
			if clause := findChildByKind(kinds, child, "export_clause"); clause != nil {
				for j := range clause.ChildCount() {
					spec := clause.Child(j)
					if kindOf(kinds, spec) != "export_specifier" {
						continue
					}
					if n := spec.ChildByFieldName("name"); n != nil {
						out[nodeText(n, src)] = true
					}
				}
				continue
			}
			// export default Name
			if hasChildKind(kinds, child, "default") {
				if name := defaultExportLocalName(kinds, child, src); name != "" {
					out[name] = true
				}
			}
		case "expression_statement":
			// CommonJS exports can publish an existing local by assignment or as a
			// value in an exported object. Only inspect module-scope expression
			// statements; a nested function/conditional assignment is not treated as
			// an unconditional module export.
			assign := findChildByKind(kinds, child, "assignment_expression")
			if assign == nil || !commonJSExportIsHostBinding(kinds, assign.ChildByFieldName("left"), src, commonJS) {
				continue
			}
			collectCommonJSExportLocals(kinds, unwrapCommonJSExportValue(kinds, assign.ChildByFieldName("right")), src, out)
		}
	}
	return out
}

// defaultExportLocalName returns the local identifier from `export default x`
// and transparent TypeScript wrappers such as `(x satisfies T)`. It follows
// only the expression wrapper chain, so identifiers in the wrapper's type do
// not get mistaken for the exported value.
func defaultExportLocalName(kinds *tsutil.KindTable, export *sitter.Node, src []byte) string {
	if export == nil {
		return ""
	}
	var value *sitter.Node
	for i := range export.NamedChildCount() {
		child := export.NamedChild(i)
		switch kindOf(kinds, child) {
		case "identifier":
			value = child
		case "parenthesized_expression", "as_expression", "satisfies_expression", "non_null_expression":
			value = child
		}
		if value != nil {
			break
		}
	}
	value = unwrapTSSyntaxExpr(kinds, value)
	if value != nil && kindOf(kinds, value) == "identifier" {
		return nodeText(value, src)
	}
	return ""
}

func unwrapCommonJSExportValue(kinds *tsutil.KindTable, node *sitter.Node) *sitter.Node {
	for node != nil {
		kind := kindOf(kinds, node)
		if kind != "parenthesized_expression" && kind != "as_expression" && kind != "satisfies_expression" && kind != "non_null_expression" {
			break
		}
		if node.NamedChildCount() == 0 {
			break
		}
		node = node.NamedChild(0)
	}
	return node
}

// collectCommonJSExportLocals records only values that directly become part of
// the assigned export object. Object keys and method names are not declarations;
// pair values, shorthand values, and nested object/array values are. The fact
// schema represents export visibility as a boolean, so nested property names
// stay in source and do not rename the local symbol.
func collectCommonJSExportLocals(kinds *tsutil.KindTable, node *sitter.Node, src []byte, out map[string]bool) {
	if node == nil {
		return
	}
	node = unwrapCommonJSExportValue(kinds, node)
	switch kindOf(kinds, node) {
	case "identifier", "shorthand_property_identifier":
		if name := strings.TrimSpace(nodeText(node, src)); name != "" {
			out[name] = true
		}
	case "object", "array":
		for i := range node.NamedChildCount() {
			child := node.NamedChild(i)
			switch kindOf(kinds, child) {
			case "shorthand_property_identifier":
				collectCommonJSExportLocals(kinds, child, src, out)
			case "pair":
				value := child.ChildByFieldName("value")
				if value == nil && child.NamedChildCount() > 1 {
					value = child.NamedChild(1)
				}
				collectCommonJSExportLocals(kinds, value, src, out)
			case "object", "array":
				collectCommonJSExportLocals(kinds, child, src, out)
			case "spread_element":
				if child.NamedChildCount() > 0 {
					collectCommonJSExportLocals(kinds, child.NamedChild(0), src, out)
				}
			}
		}
	}
}

// reactHTTPMethods are the App Router route-handler export names.
var reactHTTPMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "DELETE": true,
	"PATCH": true, "HEAD": true, "OPTIONS": true,
}

// classifySymbol enriches a symbol fact with React/Next.js semantic props
// (web_component, framework, and for route handlers method), mirroring the
// ios_component/framework classification used by the Swift extractor. body, when
// non-nil, is scanned for JSX to confirm component-ness in non-TSX files.
func classifySymbol(kinds *tsutil.KindTable, f *facts.Fact, name string, body *sitter.Node, ctx *extractCtx, symbolKind string) {
	// Next.js App Router route handler: GET/POST/... in a route.{ts,tsx} file.
	if symbolKind == facts.SymbolFunc && reactHTTPMethods[name] && isAppRouteFile(ctx.relFile) {
		f.Props["web_component"] = "route_handler"
		f.Props["method"] = name
		f.Props["framework"] = "nextjs"
		return
	}
	// SvelteKit `load` export: +page.ts/+layout.ts/+page.server.ts/+layout.server.ts
	// under routes/. Invoked by SvelteKit's router for every navigation/render,
	// never by an in-repo call — same shape as the Next.js case above.
	if symbolKind == facts.SymbolFunc && name == "load" && ctx.isSvelteKit &&
		isUnderRoutesDir(ctx.relFile) && svelteKitLoadFileBasenames[svelteKitFileBasename(ctx.relFile)] {
		f.Props["web_component"] = "route_handler"
		f.Props["framework"] = "sveltekit"
		return
	}
	// SvelteKit +server.ts HTTP-method export (GET/POST/...) under routes/.
	if symbolKind == facts.SymbolFunc && reactHTTPMethods[name] && ctx.isSvelteKit &&
		isUnderRoutesDir(ctx.relFile) && svelteKitFileBasename(ctx.relFile) == "+server" {
		f.Props["web_component"] = "route_handler"
		f.Props["method"] = name
		f.Props["framework"] = "sveltekit"
		return
	}
	// SvelteKit hooks.server.ts hooks (handle/handleError/handleFetch) — invoked by
	// SvelteKit by file/export-name convention, never by an in-repo call. Same
	// precedent as Python's framework-hook-name exclusion (gunicorn/ASGI lifespan).
	if symbolKind == facts.SymbolFunc && svelteKitHookNames[name] && ctx.isSvelteKit &&
		svelteKitFileBasename(ctx.relFile) == "hooks.server" {
		f.Props["web_component"] = "route_handler"
		f.Props["framework"] = "sveltekit"
		return
	}
	// Composable (Vue/Nuxt) or hook (React): a useXxx function.
	if symbolKind == facts.SymbolFunc && isHookName(name) {
		if ctx.isVue || ctx.isNuxt {
			f.Props["web_component"] = "composable"
			if ctx.isNuxt {
				f.Props["framework"] = "nuxt"
			} else {
				f.Props["framework"] = "vue"
			}
		} else {
			f.Props["web_component"] = "hook"
			f.Props["framework"] = "react"
		}
		return
	}
	// React component: a PascalCase function/class that renders JSX. In .tsx/.jsx
	// files a PascalCase function/class is treated as a component; elsewhere we
	// require literal JSX in the body to avoid misclassifying plain classes.
	if isComponentName(name) && (symbolKind == facts.SymbolFunc || symbolKind == facts.SymbolClass) {
		if ctx.isTSX || (body != nil && containsJSX(kinds, body)) {
			f.Props["web_component"] = "component"
			if ctx.isNextJS {
				f.Props["framework"] = "nextjs"
			} else {
				f.Props["framework"] = "react"
			}
		}
	}
}

// isHookName reports whether name follows the React hook convention useXxx.
func isHookName(name string) bool {
	if !strings.HasPrefix(name, "use") || len(name) < 4 {
		return false
	}
	c := name[3]
	return c >= 'A' && c <= 'Z'
}

// isComponentName reports whether name is PascalCase (a React component convention).
func isComponentName(name string) bool {
	return name != "" && name[0] >= 'A' && name[0] <= 'Z'
}

// isAppRouteFile reports whether relFile is a Next.js App Router route handler
// file (a route.{ts,tsx} under an "app" directory segment).
func isAppRouteFile(relFile string) bool {
	base := filepath.Base(relFile)
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".tsx"), ".ts")
	if base != "route" {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(relFile), "/") {
		if seg == "app" {
			return true
		}
	}
	return false
}

// svelteKitLoadFileBasenames are +page/+layout (client or server) file basenames
// (extension stripped) whose exported `load` function is invoked by SvelteKit's
// router for every navigation/render — never by an in-repo call.
var svelteKitLoadFileBasenames = map[string]bool{
	"+page": true, "+layout": true,
	"+page.server": true, "+layout.server": true,
}

// svelteKitHookNames are the hooks.server.ts exports SvelteKit invokes by
// file/export-name convention (request handling, error reporting, outbound
// fetch interception) — never by an in-repo call.
var svelteKitHookNames = map[string]bool{
	"handle": true, "handleError": true, "handleFetch": true,
}

// isUnderRoutesDir reports whether relFile has a "routes" path segment, mirroring
// detectSvelteKitRoute's own directory check (svelte.go).
func isUnderRoutesDir(relFile string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(relFile), "/") {
		if seg == "routes" {
			return true
		}
	}
	return false
}

// svelteKitFileBasename returns relFile's basename with its .ts/.js extension
// stripped, e.g. "+page.server.ts" -> "+page.server", "hooks.server.ts" -> "hooks.server".
func svelteKitFileBasename(relFile string) string {
	base := filepath.Base(filepath.ToSlash(relFile))
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// containsJSX reports whether the subtree rooted at node contains a JSX element.
func containsJSX(kinds *tsutil.KindTable, node *sitter.Node) bool {
	if node == nil {
		return false
	}
	switch kindOf(kinds, node) {
	case "jsx_element", "jsx_self_closing_element", "jsx_fragment":
		return true
	}
	for i := range node.ChildCount() {
		if containsJSX(kinds, node.Child(i)) {
			return true
		}
	}
	return false
}

// isComponentWrapper reports whether a call expression wraps a component, i.e. it
// calls memo / forwardRef (optionally as React.memo / React.forwardRef).
func isComponentWrapper(kinds *tsutil.KindTable, call *sitter.Node, src []byte) bool {
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return false
	}
	name := ""
	switch kindOf(kinds, fn) {
	case "identifier":
		name = nodeText(fn, src)
	case "member_expression":
		if prop := fn.ChildByFieldName("property"); prop != nil {
			name = nodeText(prop, src)
		}
	}
	return name == "memo" || name == "forwardRef"
}

func findChildByKind(kinds *tsutil.KindTable, node *sitter.Node, kind string) *sitter.Node {
	if node == nil {
		return nil
	}
	for i := range node.ChildCount() {
		child := node.Child(i)
		if kindOf(kinds, child) == kind {
			return child
		}
	}
	return nil
}

func nodeText(node *sitter.Node, src []byte) string {
	return string(src[node.StartByte():node.EndByte()])
}

// tsAliasRoot is a directory (repoPath-relative, "" = root) and the alias
// map its tsconfig declares, already qualified with dir as a prefix.
// tsAlias is one tsconfig `paths` entry. The match mode is carried explicitly because
// the two forms cannot share prefix semantics: an exact entry `@acme/common` stored as a
// bare prefix would also match `@acme/common-utils` and draw edges into the wrong
// package. tsconfig itself distinguishes them — a pattern without `*` matches the whole
// specifier and nothing else.
type tsAlias struct {
	replacement string
	// suffix is what follows the `*` in the target, for a mapping whose replacement
	// does not end at the wildcard: `"@acme/ui/*": ["./packages/ui/*/src/index.ts"]`
	// resolves `@acme/ui/forms` to `packages/ui/forms/src/index.ts`, not to
	// `packages/ui/forms`. Empty for the ordinary `["./src/*"]` shape.
	suffix string
	exact  bool
}

type tsAliasRoot struct {
	dir     string
	aliases map[string]tsAlias
}

// collectTSAliasRoots finds every directory whose tsconfig.json (or
// tsconfig.base.json) declares path aliases — unlike findTSRoot, which stops
// at the first match, this covers monorepos with one tsconfig per package.
func collectTSAliasRoots(ctx context.Context, repoPath string, inputScopes ...*inputscope.Scope) []tsAliasRoot {
	inputScope := inputscope.First(inputScopes)
	var roots []tsAliasRoot
	walkTSAliasRoots(ctx, repoPath, repoPath, &roots, inputScope)
	return roots
}

func walkTSAliasRoots(ctx context.Context, repoPath, dir string, out *[]tsAliasRoot, inputScopes ...*inputscope.Scope) {
	walkTSAliasRootsVisit(ctx, repoPath, dir, out, nil, inputscope.First(inputScopes))
}

// visit shares directory listings with configuration inventory. Both consumers
// prune hidden directories and tsSkipDirs, but retain testdata.
func walkTSAliasRootsVisit(ctx context.Context, repoPath, dir string, out *[]tsAliasRoot, visit func(string, []fs.DirEntry), inputScope *inputscope.Scope) {
	entries, listingErr := aliasDirectoryEntries(ctx, dir, inputScope, visit == nil)
	if aliases, ok := aliasesAtDirFromListing(ctx, dir, entries, listingErr, inputScope); ok {
		rel, err := filepath.Rel(repoPath, dir)
		if err != nil || rel == "." {
			rel = ""
		}
		rel = factpath.Slash(rel)

		// Concatenation, not filepath.Join, to preserve the trailing slash
		// resolveImportPath's `replacement + rest` depends on.
		//
		// Exact entries are qualified the same way: packages/tsconfig.base.json declares
		// "@excalidraw/common": ["./common/src/index.ts"], which means
		// packages/common/src/index.ts. Skipping this resolved one directory too high.
		qualified := make(map[string]tsAlias, len(aliases))
		for prefix, a := range aliases {
			if rel != "" {
				a.replacement = rel + "/" + a.replacement
			}
			qualified[prefix] = a
		}
		*out = append(*out, tsAliasRoot{dir: rel, aliases: qualified})
	}
	if listingErr != nil {
		return
	}
	if visit != nil {
		visit(dir, entries)
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || tsSkipDirs[entry.Name()] {
			continue
		}
		walkTSAliasRootsVisit(ctx, repoPath, filepath.Join(dir, entry.Name()), out, visit, inputScope)
	}
}

// aliasesAtDir tries tsconfig.json then tsconfig.base.json at dir, returning
// the first one that declares a non-empty paths map.
var tsAliasConfigNames = [...]string{"tsconfig.json", "tsconfig.base.json"}

func aliasesAtDir(ctx context.Context, dir string, inputScopes ...*inputscope.Scope) (map[string]tsAlias, bool) {
	inputScope := inputscope.First(inputScopes)
	for _, name := range tsAliasConfigNames {
		if aliases, ok := tryParseTSConfigAliases(ctx, filepath.Join(dir, name), inputScope); ok {
			return aliases, true
		}
	}
	return nil, false
}

// aliasesForDir returns the alias map of the root whose dir is the longest
// matching ancestor-or-equal prefix of dir, or nil if none match.
func aliasesForDir(roots []tsAliasRoot, dir string) map[string]tsAlias {
	dir = filepath.ToSlash(dir)
	var best *tsAliasRoot
	bestLen := -1
	for i := range roots {
		r := &roots[i]
		if r.dir != "" && dir != r.dir && !strings.HasPrefix(dir, r.dir+"/") {
			continue
		}
		if len(r.dir) > bestLen {
			best = r
			bestLen = len(r.dir)
		}
	}
	if best == nil {
		return nil
	}
	return best.aliases
}

// tryParseTSConfigAliases reads path alias mappings from a tsconfig.json,
// e.g. "@/*": ["./src/*"] maps prefix "@/" to replacement "src/". ok is
// false if the file and its relative extends chain are missing/invalid or declare
// no usable paths. Targets are rebased to the child config's directory so the caller
// can qualify them exactly as it qualifies aliases declared directly in that child.

type tsConfigAliasFile struct {
	Extends         string `json:"extends"`
	CompilerOptions struct {
		// BaseUrl is what a non-relative `paths` target is resolved against.
		// TypeScript resolves `"@common/*": ["common/*"]` under a `baseUrl` of
		// "./src" to src/common/*, and ignoring it resolved one directory too
		// high — which in one workspace meant every aliased import in the
		// application resolved to nothing, and with it every module composition
		// edge those imports carry.
		BaseURL string              `json:"baseUrl"`
		Paths   map[string][]string `json:"paths"`
	} `json:"compilerOptions"`
}

// stripJSONC removes comments and trailing commas without touching comment-looking
// text inside strings. tsconfig.json is JSONC in practice; using encoding/json directly
// made a perfectly ordinary commented config indistinguishable from a missing one.
func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	quote, escaped := byte(0), false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if quote != 0 {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '/' {
			i += 2
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			if i < len(data) {
				out = append(out, data[i])
			}
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '*' {
			i += 2
			for i+1 < len(data) && (data[i] != '*' || data[i+1] != '/') {
				i++
			}
			i++
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(data) && (data[j] == ' ' || data[j] == '\t' || data[j] == '\n' || data[j] == '\r') {
				j++
			}
			if j < len(data) && (data[j] == '}' || data[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func readTSConfig(ctx context.Context, path string, inputScopes ...*inputscope.Scope) (tsConfigAliasFile, error) {
	inputScope := inputscope.First(inputScopes)
	data, err := overlayReadFile(ctx, path, inputScope)
	if err != nil {
		return tsConfigAliasFile{}, err
	}
	var config tsConfigAliasFile
	if err := json.Unmarshal(stripJSONC(data), &config); err != nil {
		return tsConfigAliasFile{}, err
	}
	return config, nil
}

func resolveTSConfigExtends(from, spec string) string {
	if spec == "" || (!strings.HasPrefix(spec, ".") && !filepath.IsAbs(spec)) {
		return ""
	}
	p := spec
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(from), filepath.FromSlash(p)) //factpath:host
	}
	if filepath.Ext(p) == "" {
		p += ".json"
	}
	return filepath.Clean(p) //factpath:host
}

func tryParseTSConfigAliases(ctx context.Context, tsconfigPath string, inputScopes ...*inputscope.Scope) (map[string]tsAlias, bool) {
	inputScope := inputscope.First(inputScopes)
	originDir := filepath.Dir(tsconfigPath) //factpath:host
	path := filepath.Clean(tsconfigPath)    //factpath:host
	seen := map[string]bool{}
	for depth := 0; depth < 32; depth++ {
		if seen[path] {
			return nil, false
		}
		seen[path] = true
		config, err := readTSConfig(ctx, path, inputScope)
		if err != nil {
			return nil, false
		}
		// TypeScript replaces (rather than merges) an inherited paths map. The first
		// declaration while walking child to parent is therefore the effective one.
		if config.CompilerOptions.Paths != nil {
			return parseTSConfigAliases(config, path, originDir)
		}
		path = resolveTSConfigExtends(path, strings.TrimSpace(config.Extends))
		if path == "" {
			return nil, false
		}
	}
	return nil, false
}

func parseTSConfigAliases(config tsConfigAliasFile, declaringPath, originDir string) (map[string]tsAlias, bool) {
	declaringDir := filepath.Dir(declaringPath) //factpath:host
	base := strings.TrimSpace(config.CompilerOptions.BaseURL)
	if base == "" {
		base = "."
	}
	absoluteBase := filepath.Clean(filepath.Join(declaringDir, filepath.FromSlash(base))) //factpath:host
	toOrigin := func(target string) string {
		target = strings.TrimSpace(target)
		root := absoluteBase
		if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
			root = declaringDir
		}
		abs := filepath.Clean(filepath.Join(root, filepath.FromSlash(target))) //factpath:host
		rel, err := filepath.Rel(originDir, abs)
		if err != nil {
			return filepath.ToSlash(abs)
		}
		return filepath.ToSlash(rel)
	}

	aliases := make(map[string]tsAlias)
	for pattern, targets := range config.CompilerOptions.Paths {
		if len(targets) == 0 {
			continue
		}
		target := toOrigin(targets[0])
		switch {
		case strings.HasSuffix(pattern, "*") && strings.Contains(target, "*"):
			prefix := strings.TrimSuffix(pattern, "*")
			head, tail, _ := strings.Cut(target, "*")
			aliases[prefix] = tsAlias{replacement: head, suffix: tail}
		case !strings.HasSuffix(pattern, "*") && !strings.HasSuffix(target, "*"):
			aliases[pattern] = tsAlias{replacement: target, exact: true}
		}
	}
	return aliases, len(aliases) > 0
}

// bindImportTarget maps a specifier onto a known source file and the module
// directory that file belongs to. RelImports.Target must match KindModule.Name
// (the directory) so graphsession idIndex can resolve the edge. The exact file
// is returned separately and stored as target_file so ResolvedFiles / invalidation
// keep file granularity. Missing internals stay on the unresolved path.
func bindImportTarget(importPath, fileDir string, aliases map[string]tsAlias, knownFiles map[string]bool) (file, moduleDir, replaySpec string, external bool) {
	resolved, external := resolveImportPath(importPath, fileDir, aliases)
	if external {
		return resolved, "", resolved, true
	}
	replaySpec = resolved
	if _, query, ok := viteVersionedRelativeSpecifier(importPath); ok {
		// Preserve the authored Vite instance query in the graph fact while the
		// source file path below is resolved without that runtime-instance suffix.
		replaySpec += query
	}
	if file, dir, ok := resolveModuleFile(resolved, knownFiles); ok {
		return file, dir, replaySpec, false
	}
	return resolved, "", replaySpec, false
}

// viteVersionedRelativeSpecifier recognizes Vite's source-backed `?v=<id>`
// module-instance query on relative imports. It deliberately leaves raw, url,
// worker, package, virtual, hash-prefixed, and unknown queries untouched.
func viteVersionedRelativeSpecifier(importPath string) (path, query string, ok bool) {
	if !strings.HasPrefix(importPath, ".") {
		return "", "", false
	}
	i := strings.IndexByte(importPath, '?')
	if i < 0 {
		return "", "", false
	}
	query = importPath[i:]
	if !validViteVersionQuery(query) {
		return "", "", false
	}
	return importPath[:i], query, true
}

func validViteVersionQuery(query string) bool {
	if !strings.HasPrefix(query, "?v=") || len(query) == 3 {
		return false
	}
	for _, c := range query[3:] {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func splitViteVersionQuery(spec string) (path, query string, ok bool) {
	i := strings.IndexByte(spec, '?')
	if i < 0 {
		return "", "", false
	}
	query = spec[i:]
	if !validViteVersionQuery(query) {
		return "", "", false
	}
	return spec[:i], query, true
}

// resolveImportPath normalizes a TypeScript import path to a filesystem-relative path.
// It handles path aliases (@/), relative imports (./), and identifies external packages.
//
// When several aliases match, the LONGEST prefix wins. Two rules in one:
//
//   - Correctness. tsconfig `paths` resolution is most-specific-first, so a project
//     mapping both "@acme/schema" and "@acme/" means the former for "@acme/schema/x".
//     Taking any match resolved such imports to the wrong module.
//   - Determinism. This used to `range` the alias map and return on first match. Go
//     randomizes map iteration, so on a monorepo that maps a package BOTH to its source
//     and to its built output, the same import resolved to a different module on
//     different runs — and the snapshot stopped being reproducible. Measured on a
//     15k-file monorepo: 2 facts of 163,582 flipped between runs, which was enough to
//     make `enola check` report `edges +6/-6` on a tree nobody had touched. A delta
//     tool that invents churn is worse than one that is merely incomplete, because the
//     churn is indistinguishable from a real change.
//
// Ties are broken on the prefix string so the result is a total order, not merely a
// less-arbitrary one.
func resolveImportPath(importPath, fileDir string, aliases map[string]tsAlias) (string, bool) {
	if path, _, ok := viteVersionedRelativeSpecifier(importPath); ok {
		importPath = path
	}
	// An exact entry wins outright. tsconfig resolves most-specific-first and a pattern
	// with no `*` matches the whole specifier and nothing else, so it cannot be ranked
	// against prefixes by length — `@acme/common` (exact) and `@acme/` (prefix) both
	// match `@acme/common`, and the exact one is the answer.
	if a, ok := aliases[importPath]; ok && a.exact {
		return factpath.Clean(a.replacement), false
	}

	bestPrefix, bestAlias := "", tsAlias{}
	for prefix, a := range aliases {
		if a.exact || !strings.HasPrefix(importPath, prefix) {
			continue
		}
		if len(prefix) > len(bestPrefix) || (len(prefix) == len(bestPrefix) && prefix < bestPrefix) {
			bestPrefix, bestAlias = prefix, a
		}
	}
	if bestPrefix != "" {
		rest := strings.TrimPrefix(importPath, bestPrefix)
		return factpath.Clean(bestAlias.replacement + rest + bestAlias.suffix), false
	}

	// Relative imports
	if strings.HasPrefix(importPath, ".") {
		resolved := factpath.Clean(factpath.Join(fileDir, importPath))
		return resolved, false
	}

	// Everything else is external (react, next/image, @tanstack/react-query, etc.)
	return importPath, true
}

// tsModuleExts are the source extensions a bare import path may resolve to, tried in
// TS-before-JS order (a project with both prefers the typed file).
var tsModuleExts = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".vue", ".svelte", ".gts", ".gjs"}

// resolveModuleFile resolves an extensionless internal import path to the actual
// source file backing it, using the set of known indexed files. It returns the
// resolved file path, the directory that owns its symbols, and whether a match was
// found. A file module (`./utils` → utils.ts) owns symbols under its PARENT dir (the
// symbol naming convention "<dir>.<sym>" uses filepath.Dir of the file); a folder
// module (`./feed_item` → feed_item/index.tsx) owns symbols under the folder itself.
// This is what lets a default import bind to the folder-index default export, whose
// name (fileSymbolName → "<Folder>Index") is otherwise unmatchable.
func resolveModuleFile(resolved string, knownFiles map[string]bool) (indexPath, dir string, ok bool) {
	resolved = filepath.ToSlash(resolved)
	// The path may already name a file. A tsconfig exact alias maps a bare package
	// specifier straight onto its entry point — `"@acme/ui": ["./packages/ui/src/
	// index.ts"]` — so the resolved path carries its extension, and appending another
	// one matched nothing. Every caller then read the import as unresolvable: in one
	// workspace that was every lazily-loaded feature module in the application.
	// TypeScript ESM / nodenext / bundler: a specifier written with a JS emit
	// extension substitutes onto the matching source extension. Candidates are
	// tried before the literal .js/.mjs/.cjs/.jsx path so a .ts sibling wins
	// when both exist; a genuine JS file is the last candidate.
	if cands := tsExtensionSubstitutionCandidates(resolved); len(cands) > 0 {
		var declFallback string
		for _, cand := range cands {
			if !knownFiles[cand] {
				continue
			}
			if isTSDeclarationPath(cand) {
				if declFallback == "" {
					declFallback = cand
				}
				continue
			}
			return cand, factpath.Dir(cand), true
		}
		if declFallback != "" {
			return declFallback, factpath.Dir(declFallback), true
		}
		return "", "", false
	}
	if knownFiles[resolved] {
		return resolved, factpath.Dir(resolved), true
	}
	for _, ext := range tsModuleExts {
		if knownFiles[resolved+ext] {
			return resolved + ext, factpath.Dir(resolved), true
		}
	}
	for _, ext := range tsModuleExts {
		if idx := resolved + "/index" + ext; knownFiles[idx] {
			return idx, resolved, true
		}
	}
	// Declaration-only modules (.d.ts) after every implementation and folder-index
	// candidate. Explicit .json / .js paths never reach this branch.
	for _, ext := range []string{".d.ts", ".d.mts", ".d.cts"} {
		if knownFiles[resolved+ext] {
			return resolved + ext, factpath.Dir(resolved), true
		}
	}
	for _, ext := range []string{".d.ts", ".d.mts", ".d.cts"} {
		if idx := resolved + "/index" + ext; knownFiles[idx] {
			return idx, resolved, true
		}
	}
	return "", "", false
}

// tsExtensionSubstitutionCandidates is TypeScript's emit-extension rewrite for
// moduleResolution node16/nodenext/bundler. Longer suffixes (.mjs/.cjs/.jsx)
// are matched before .js. Each list is tried in the handbook order; callers
// must not strip an unknown extension.
func tsExtensionSubstitutionCandidates(resolved string) []string {
	switch {
	case strings.HasSuffix(resolved, ".mjs"):
		stem := strings.TrimSuffix(resolved, ".mjs")
		return []string{stem + ".mts", stem + ".mjs", stem + ".d.mts"}
	case strings.HasSuffix(resolved, ".cjs"):
		stem := strings.TrimSuffix(resolved, ".cjs")
		return []string{stem + ".cts", stem + ".cjs", stem + ".d.cts"}
	case strings.HasSuffix(resolved, ".jsx"):
		stem := strings.TrimSuffix(resolved, ".jsx")
		return []string{stem + ".tsx", stem + ".jsx", stem + ".d.ts"}
	case strings.HasSuffix(resolved, ".js"):
		stem := strings.TrimSuffix(resolved, ".js")
		return []string{stem + ".ts", stem + ".tsx", stem + ".js", stem + ".d.ts"}
	default:
		return nil
	}
}

func isTSDeclarationPath(path string) bool {
	base := filepath.Base(path)
	return strings.Contains(base, ".d.")
}

// buildImportSymbols returns locally-bound import name → canonical symbol name
// and, when the specifier resolves to a known file, that file path. The file is
// call-resolution provenance: same-directory imports share "<dir>.<export>" with
// a local of the same spelling.
// fact name for named imports from internal modules. It lets bare calls to
// imported functions (e.g. `formatName()`) resolve to the callee's declaration
// fact. Symbols declared in an imported module are named "<moduleDir>.<exportName>",
// where moduleDir is the directory of the resolved module file — this matches the
// common file-module case (e.g. import "./utils" → utils.ts → "<dir>.foo").
func buildImportSymbols(kinds *tsutil.KindTable, root *sitter.Node, src []byte, relFile string, aliases map[string]tsAlias, knownFiles map[string]bool, readSrc func(string) []byte, cache *namedExportCache, sideReads map[string]bool) (map[string]string, map[string]string, map[string]string, map[string]string) {
	fileDir := factpath.Dir(relFile)
	m := make(map[string]string)
	files := make(map[string]string)
	nsDirs := make(map[string]string)
	nsIndex := make(map[string]string)
	note := func(f string) {
		if sideReads == nil {
			return
		}
		f = filepath.ToSlash(f)
		if f != "" && f != filepath.ToSlash(relFile) {
			sideReads[f] = true
		}
	}
	for i := range root.ChildCount() {
		child := root.Child(i)
		if kindOf(kinds, child) != "import_statement" {
			continue
		}
		source := findChildByKind(kinds, child, "string")
		if source == nil {
			continue
		}
		importPath := strings.Trim(nodeText(source, src), `"'`)
		resolved, isExternal := resolveImportPath(importPath, fileDir, aliases)
		if isExternal {
			continue // external modules have no local declaration facts
		}
		moduleDir := factpath.Dir(resolved)
		indexPath := ""
		foundFile := false
		if idx, dir, found := resolveModuleFile(resolved, knownFiles); found {
			moduleDir = dir
			indexPath = idx
			foundFile = true
		}

		clause := findChildByKind(kinds, child, "import_clause")
		if clause == nil {
			continue
		}
		if ns := findChildByKind(kinds, clause, "namespace_import"); ns != nil {
			if id := findChildByKind(kinds, ns, "identifier"); id != nil {
				local := nodeText(id, src)
				nsDirs[local] = moduleDir
				if key := namespaceFileProvenance(indexPath, resolved, foundFile); key != "" {
					nsIndex[local] = key
				}
			}
		}
		for j := range clause.ChildCount() {
			c := clause.Child(j)
			if kindOf(kinds, c) != "identifier" {
				continue
			}
			local := nodeText(c, src)
			if local == "" {
				continue
			}
			target, leaf := bindImportedSymbol(moduleDir, indexPath, "default", resolved, foundFile, readSrc, aliases, knownFiles, cache, note)
			m[local] = target
			if leaf != "" {
				files[local] = leaf
			}
		}
		named := findChildByKind(kinds, clause, "named_imports")
		if named == nil {
			continue
		}
		for j := range named.ChildCount() {
			spec := named.Child(j)
			if kindOf(kinds, spec) != "import_specifier" {
				continue
			}
			nameNode := spec.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			exportName := nodeText(nameNode, src)
			local := exportName
			if aliasNode := spec.ChildByFieldName("alias"); aliasNode != nil {
				local = nodeText(aliasNode, src)
			}
			target, leaf := bindImportedSymbol(moduleDir, indexPath, exportName, resolved, foundFile, readSrc, aliases, knownFiles, cache, note)
			m[local] = target
			if leaf != "" {
				files[local] = leaf
			}
		}
	}
	return m, files, nsDirs, nsIndex
}

func namespaceFileProvenance(indexPath, resolved string, foundFile bool) string {
	if foundFile && indexPath != "" {
		return indexPath
	}
	if resolved != "" {
		return filepath.ToSlash(resolved)
	}
	return indexPath
}

// bindCJSRequireIdentifier records `const x = require('./m')` as both a
// namespace (`x.work()`) and a value/callable (`x()`, `mount(x)`). The value
// target uses the local name as the export spelling (existing CommonJS
// file_ref contract). Missing modules keep specifier provenance via bindValue.
func bindCJSRequireIdentifier(local, moduleDir, indexPath, resolved string, foundFile bool, named, namedF, ns, nsF map[string]string, bindValue func(local, moduleDir, exportName, indexPath, resolved string, foundFile bool)) {
	if local == "" {
		return
	}
	if ns != nil {
		ns[local] = moduleDir
		if key := namespaceFileProvenance(indexPath, resolved, foundFile); key != "" && nsF != nil {
			nsF[local] = key
		}
	}
	if bindValue != nil {
		bindValue(local, moduleDir, local, indexPath, resolved, foundFile)
	}
	_ = named
	_ = namedF
}

func bindNamespaceExport(moduleDir, nsFile, exportName string, ctx *extractCtx, note func(string)) (target, file string) {
	if ctx == nil || exportName == "" {
		return "", ""
	}
	idx := nsFile
	found := idx != "" && ctx.knownFiles[filepath.ToSlash(idx)]
	if !found && idx != "" {
		if leaf, _, ok := resolveModuleFile(idx, ctx.knownFiles); ok {
			found, idx = true, leaf
		}
	}
	return bindImportedSymbol(moduleDir, idx, exportName, nsFile, found, ctx.readSrc, ctx.aliases, ctx.knownFiles, ctx.exportCache, note)
}

func moduleRequireValueBound(ctx *extractCtx) bool {
	if ctx == nil {
		return false
	}
	if ctx.importMap["require"] != "" || ctx.nsDirs["require"] != "" {
		return true
	}
	return ctx.localNames["require"]
}

func bindImportedSymbol(moduleDir, indexPath, exportName, resolved string, foundFile bool, readSrc func(string) []byte, aliases map[string]tsAlias, knownFiles map[string]bool, cache *namedExportCache, note func(string)) (target, file string) {
	target = moduleDir + "." + exportName
	if foundFile && indexPath != "" {
		leaf, orig, kind := bindNamedImportFile(indexPath, exportName, readSrc, aliases, knownFiles, cache, note)
		if kind == followMany {
			return target, ""
		}
		if leaf != "" {
			file = leaf
			name := exportName
			if kind == followOne && orig != "" {
				name = orig
			}
			if name == "default" && orig != "" && orig != "default" {
				name = orig
			}
			target = factpath.Dir(leaf) + "." + name
		}
		return target, file
	}
	if resolved != "" {
		if file, _, ok := resolveModuleFile(resolved, knownFiles); ok {
			return target, file
		}
		// Keep explicit unresolved specifier provenance so later auto-import
		// passes cannot replace a named import that failed to bind.
		return target, filepath.ToSlash(resolved)
	}
	return target, ""
}

// collectFileScopeCallNames records module-scope bindings that a bare call in
// this file may refer to, including destructured and non-function consts.
// Nested/parameter bindings are handled by the existing shadow walk.
func collectFileScopeCallNames(kinds *tsutil.KindTable, root *sitter.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	if root == nil {
		return out
	}
	for i := range root.ChildCount() {
		n := root.Child(i)
		kind := kindOf(kinds, n)
		if kind == "export_statement" {
			if n.NamedChildCount() > 0 {
				n = n.NamedChild(0)
				kind = kindOf(kinds, n)
			}
		}
		switch kind {
		case "function_declaration", "generator_function_declaration", "class_declaration", "class":
			if name := n.ChildByFieldName("name"); name != nil {
				out[nodeText(name, src)] = true
			}
		case "lexical_declaration", "variable_declaration":
			for j := range n.ChildCount() {
				decl := n.Child(j)
				if kindOf(kinds, decl) != "variable_declarator" {
					continue
				}
				nameNode := decl.ChildByFieldName("name")
				if nameNode == nil {
					nameNode = findChildByKind(kinds, decl, "identifier")
				}
				for _, name := range bindingNamesFromPattern(kinds, nameNode, src) {
					if name != "" {
						out[name] = true
					}
				}
			}
		}
	}
	return out
}

// isTSScriptMode preserves TypeScript's shared-global behavior for classic script
// files. ES modules and CommonJS files have file-private scope even when a name is
// not imported; a directory match alone must not bind an unbound module name.
func isTSScriptMode(kinds *tsutil.KindTable, root *sitter.Node, relFile string, src []byte) bool {
	ext := strings.ToLower(filepath.Ext(relFile))
	if ext == ".cjs" || ext == ".mjs" || ext == ".cts" || ext == ".mts" {
		return false
	}
	if root == nil {
		return true
	}
	for i := range root.ChildCount() {
		switch kindOf(kinds, root.Child(i)) {
		case "import_statement", "import_alias", "import_equals_declaration", "export_statement":
			return false
		}
	}
	commonJS := false
	var scan func(*sitter.Node)
	scan = func(n *sitter.Node) {
		if n == nil || commonJS {
			return
		}
		if kindOf(kinds, n) == "call_expression" {
			fn := n.ChildByFieldName("function")
			if fn != nil && kindOf(kinds, fn) == "identifier" && nodeText(fn, src) == "require" {
				commonJS = true
				return
			}
		}
		if kindOf(kinds, n) == "member_expression" {
			obj, prop := n.ChildByFieldName("object"), n.ChildByFieldName("property")
			if obj != nil && prop != nil && kindOf(kinds, obj) == "identifier" &&
				((nodeText(obj, src) == "module" && nodeText(prop, src) == "exports") || nodeText(obj, src) == "exports") {
				commonJS = true
				return
			}
		}
		if kindOf(kinds, n) == "meta_property" && nodeText(n, src) == "import.meta" {
			commonJS = true
			return
		}
		for i := range n.ChildCount() {
			scan(n.Child(i))
		}
	}
	scan(root)
	return !commonJS
}

// collectTSFileRefs performs a whole-file reference pass for the dead-code detector.
//
// The per-function call walk (collectCallsWithMetrics) only records call_expression
// edges inside function bodies, so it misses the ways a React/CommonJS codebase
// actually uses a symbol: rendering a component in JSX (<Foo/>), passing an imported
// identifier as a value (route configs — `{ component: Foo }`), namespace member
// access (`ns.foo`), and require()-bound names. Many of these live at module scope
// (top-level route arrays), which has no enclosing symbol fact to hang an edge on.
//
// We fold every such reference into a single KindFileRef fact — the reference-only
// carrier the dead-code detector already consumes for top-level references — so
// genuinely-used code is not mis-reported as dead. References are matched downstream
// by short name, so binding a local import name to "<moduleDir>.<name>" is enough
// even when the canonical declaration lives behind a folder index (the last segment
// still matches). This only ever ADDS references, so it can hide a real orphan but
// never invent a false one — the detector's deliberate conservative bias.
//
// kind selects the emitted fact kind: facts.KindFileRef for the production
// file-scope pass, facts.KindTestRef when the caller is ExtractTestRefs walking a
// test/spec file. The walk and resolvers are identical either way — a reference
// from a test is spelled exactly as the same reference from production code.
func (e *TSExtractor) collectTSFileRefs(kinds *tsutil.KindTable, root *sitter.Node, ctx *extractCtx, aliases map[string]tsAlias, kind string) []facts.Fact {
	src := ctx.src
	fileDir := factpath.Dir(ctx.relFile)
	internal := make(map[string]string) // local name -> canonical target (internal modules only)
	internalFiles := make(map[string]string)
	namespaces := make(map[string]string)     // `import * as ns` local -> module dir
	namespaceFiles := make(map[string]string) // `import * as ns` local -> module file
	var reexports []facts.Relation            // proven source-export targets of `export { x } from './y'`
	var defaultRefs []facts.Relation          // proven default-export targets of default-imported modules
	typeReexports := map[int]bool{}           // indexes of reexports written as types only
	var typeReexportSides []facts.Relation    // types that are declared apart from the re-exported value
	internalTypes := map[string][2]string{}   // local name -> type target and file, when apart from the value

	note := func(f string) {
		if ctx.sideReads == nil {
			return
		}
		f = filepath.ToSlash(f)
		if f != "" && f != filepath.ToSlash(ctx.relFile) {
			ctx.sideReads[f] = true
		}
	}
	externalLocals := map[string]bool{}
	typeOnlyImportLocals := collectTypeOnlyImportLocals(kinds, root, src)
	if ctx.externalNames != nil {
		for n := range ctx.externalNames {
			externalLocals[n] = true
		}
	}
	bind := func(local, moduleDir, exportName, indexPath, resolved string, foundFile bool) {
		if local == "" {
			return
		}
		target, file := bindImportedSymbol(moduleDir, indexPath, exportName, resolved, foundFile, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, note)
		internal[local] = target
		if file != "" {
			internalFiles[local] = file
		}
	}
	// typeTarget resolves the type of an export whose value is declared elsewhere.
	typeTarget := func(indexPath, exportName string) (target, file string, ok bool) {
		var hops []string
		side, ok := followTypeSide(indexPath, exportName, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, func(f string) { hops = append(hops, f) }, map[string]bool{})
		if !ok {
			return "", "", false
		}
		for _, hop := range hops {
			note(hop)
		}
		if side.own {
			return factpath.Dir(side.module) + "." + side.name, side.module, true
		}
		target, file = bindImportedSymbol(factpath.Dir(side.module), side.module, side.name, "", true, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, note)
		return target, file, true
	}
	// resolveModule resolves an import specifier to its owning module directory and,
	// when the backing file is known, that file's path (for computing the module's
	// default-export name). ok is false for external modules. It prefers the exact
	// file/folder-index from the known-files set — so a folder module resolves to the
	// folder itself, not its parent — falling back to filepath.Dir when the target
	// isn't indexed (still lets short-name matching link named imports).
	resolveModule := func(node *sitter.Node) (moduleDir, indexPath string, ok bool) {
		if node == nil {
			return "", "", false
		}
		importPath := strings.Trim(nodeText(node, src), `"'`)
		resolved, isExternal := resolveImportPath(importPath, fileDir, aliases)
		if isExternal {
			return "", "", false
		}
		if idx, dir, found := resolveModuleFile(resolved, ctx.knownFiles); found {
			return dir, idx, true
		}
		return factpath.Dir(resolved), "", true
	}

	// Pass 1: parse the bindings — static imports, `export … from` re-exports, and
	// require()/dynamic-import assignments — into name → target maps.
	for i := range root.ChildCount() {
		child := root.Child(i)
		switch kindOf(kinds, child) {
		case "import_statement":
			moduleDir, indexPath, ok := resolveModule(findChildByKind(kinds, child, "string"))
			if !ok {
				continue
			}
			clause := findChildByKind(kinds, child, "import_clause")
			if clause == nil {
				continue
			}
			for j := range clause.ChildCount() {
				c := clause.Child(j)
				switch kindOf(kinds, c) {
				case "identifier": // default import: `import Foo from './x'`
					local := nodeText(c, src)
					bind(local, moduleDir, "default", indexPath, "", indexPath != "")
					if target, file, ok := typeTarget(indexPath, "default"); ok {
						internalTypes[local] = [2]string{target, file}
					}
					// A default import IS a use of the module's default export.
					if indexPath != "" {
						target, file := bindImportedSymbol(moduleDir, indexPath, "default", "", indexPath != "", ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, note)
						defaultRefs = append(defaultRefs, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: file})
					}
				case "namespace_import": // `import * as ns from './x'`
					if id := findChildByKind(kinds, c, "identifier"); id != nil {
						local := nodeText(id, src)
						namespaces[local] = moduleDir
						resolved := ""
						if srcNode := findChildByKind(kinds, child, "string"); srcNode != nil {
							importPath := strings.Trim(nodeText(srcNode, src), `"'`)
							if r, ext := resolveImportPath(importPath, fileDir, aliases); !ext {
								resolved = r
							}
						}
						if key := namespaceFileProvenance(indexPath, resolved, indexPath != ""); key != "" {
							namespaceFiles[local] = key
						}
					}
				case "named_imports":
					for k := range c.ChildCount() {
						spec := c.Child(k)
						if kindOf(kinds, spec) != "import_specifier" {
							continue
						}
						nameNode := spec.ChildByFieldName("name")
						if nameNode == nil {
							continue
						}
						exportName := nodeText(nameNode, src)
						local := exportName
						if a := spec.ChildByFieldName("alias"); a != nil {
							local = nodeText(a, src)
						}
						resolved := ""
						if srcNode := findChildByKind(kinds, child, "string"); srcNode != nil {
							importPath := strings.Trim(nodeText(srcNode, src), `"'`)
							if r, ext := resolveImportPath(importPath, fileDir, aliases); !ext {
								resolved = r
							}
						}
						bind(local, moduleDir, exportName, indexPath, resolved, indexPath != "")
						if target, file, ok := typeTarget(indexPath, exportName); ok {
							internalTypes[local] = [2]string{target, file}
						}
						if indexPath != "" {
							// A side read is recorded only when the chain ends in a
							// namespace: the direct import already covers the rest.
							var hops []string
							collect := func(f string) { hops = append(hops, f) }
							if mod, ok := followNamespaceExport(indexPath, exportName, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, collect, map[string]bool{}); ok {
								for _, hop := range hops {
									note(hop)
								}
								namespaces[local] = factpath.Dir(mod)
								namespaceFiles[local] = mod
							}
						}
					}
				}
			}
		case "export_statement":
			// `export { a, default as b } from './y'` re-exports y's symbols; record a
			// reference to each so a symbol consumed only through a barrel is not
			// mis-reported as dead (matched by short name downstream).
			moduleDir, indexPath, ok := resolveModule(child.ChildByFieldName("source"))
			if !ok {
				continue
			}
			if clause := findChildByKind(kinds, child, "export_clause"); clause != nil {
				resolved := ""
				if srcNode := child.ChildByFieldName("source"); srcNode != nil {
					importPath := strings.Trim(nodeText(srcNode, src), `"'`)
					if r, ext := resolveImportPath(importPath, fileDir, aliases); !ext {
						resolved = r
					}
				}
				for k := range clause.ChildCount() {
					spec := clause.Child(k)
					if kindOf(kinds, spec) != "export_specifier" {
						continue
					}
					orig, _, ok := exportSpecifierNames(kinds, spec, src)
					if !ok {
						continue
					}
					typeOnly := tsExportIsTypeOnly(kinds, child, spec, src)
					sideTarget, sideFile, apart := typeTarget(indexPath, orig)
					if apart && typeOnly {
						typeReexports[len(reexports)] = true
						reexports = append(reexports, facts.Relation{Kind: facts.RelCalls, Target: sideTarget, TargetFile: sideFile})
						continue
					}
					if apart {
						typeReexportSides = append(typeReexportSides, facts.Relation{Target: sideTarget, TargetFile: sideFile})
					}
					if typeOnly {
						typeReexports[len(reexports)] = true
					}
					// Target the SOURCE export (orig), never the public alias.
					// `export { default as X }` still uses the module default name.
					sideNote := func(f string) {
						if ctx.sideReads == nil {
							return
						}
						f = filepath.ToSlash(f)
						if f != "" && f != filepath.ToSlash(ctx.relFile) {
							ctx.sideReads[f] = true
						}
					}
					if orig == "default" && indexPath != "" {
						sideNote(indexPath)
						target, file := bindImportedSymbol(moduleDir, indexPath, "default", resolved, true, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, sideNote)
						reexports = append(reexports, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: file})
						continue
					}
					target, file := bindImportedSymbol(moduleDir, indexPath, orig, resolved, indexPath != "", ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, sideNote)
					reexports = append(reexports, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: file})
				}
			}
		case "lexical_declaration", "variable_declaration":
			// CommonJS: `const x = require('./y')` / `const { a } = require('./y')`,
			// including `require('./y') as typeof import('./y')`. Identifier
			// bindings are namespaces (`sdk.work()`) and values (`x()`, `mount(x)`).
			for j := range child.ChildCount() {
				d := child.Child(j)
				if kindOf(kinds, d) != "variable_declarator" {
					continue
				}
				spec, ok := literalRequireSpecifier(kinds, d.ChildByFieldName("value"), src)
				if !ok || moduleRequireValueBound(ctx) {
					continue
				}
				resolved, isExternal := resolveImportPath(spec, fileDir, aliases)
				if isExternal {
					continue
				}
				var moduleDir, indexPath string
				foundFile := false
				if idx, dir, found := resolveModuleFile(resolved, ctx.knownFiles); found {
					moduleDir, indexPath, foundFile = dir, idx, true
				} else {
					moduleDir = factpath.Dir(resolved)
				}
				nameNode := d.ChildByFieldName("name")
				if nameNode == nil {
					continue
				}
				switch kindOf(kinds, nameNode) {
				case "identifier":
					local := nodeText(nameNode, src)
					if local == "" {
						continue
					}
					bindCJSRequireIdentifier(local, moduleDir, indexPath, resolved, foundFile, internal, internalFiles, namespaces, namespaceFiles, func(local, moduleDir, exportName, indexPath, resolved string, foundFile bool) {
						bind(local, moduleDir, exportName, indexPath, resolved, foundFile)
					})
				case "object_pattern":
					for _, b := range objectPatternImportBindings(kinds, nameNode, src) {
						bind(b.local, moduleDir, b.export, indexPath, resolved, foundFile)
					}
				}
			}
		}
	}

	// Pass 2: walk the whole tree collecting references — to the imported/required
	// bindings above and, in call positions, to same-module declarations.
	var uses []tsUse
	javaScript := false
	switch filepath.Ext(ctx.relFile) {
	case ".js", ".jsx", ".mjs", ".cjs":
		javaScript = true
	}
	add := func(n *sitter.Node, t, file string, k tsUseKind) {
		if t == "" || n == nil {
			return
		}
		if javaScript && k == tsUseType {
			k = tsUseValue // no types to name; an error-recovered tree read it so
		}
		uses = append(uses, tsUse{pos: n.StartByte(), target: t, file: file, kind: k})
	}
	topElements, memberElements := tsSameFileElements(ctx.elements, ctx)
	moduleValues, moduleTypes := tsModuleNames(kinds, root, src)
	sideNote := func(f string) {
		if ctx.sideReads == nil {
			return
		}
		f = filepath.ToSlash(f)
		if f != "" && f != filepath.ToSlash(ctx.relFile) {
			ctx.sideReads[f] = true
		}
	}
	callFile := func(name string) string {
		if f := internalFiles[name]; f != "" {
			return f
		}
		if ctx.localNames[name] {
			return ctx.relFile
		}
		return ""
	}
	var frShadows []map[string]bool
	var frTypeShadows []map[string]bool
	var frImp []map[string]string
	var frImpF []map[string]string
	var frNS []map[string]string
	var frNSF []map[string]string
	var frLocalTargets []map[string]string
	var frPreImp []map[string]string
	var frPreImpF []map[string]string
	var frPreNS []map[string]string
	var frPreNSF []map[string]string
	frFnNesting := 0
	moduleBlockTargets := make(map[uint]map[string]string)
	for _, scope := range collectTSModuleBlockScopes(kinds, root, src, ctx.dir) {
		moduleBlockTargets[scope.node.StartByte()] = scope.targets
	}
	frPush := func(names ...string) {
		s := map[string]bool{}
		for _, name := range names {
			if name != "" {
				s[name] = true
			}
		}
		frShadows = append(frShadows, s)
		frTypeShadows = append(frTypeShadows, map[string]bool{})
		frImp = append(frImp, map[string]string{})
		frImpF = append(frImpF, map[string]string{})
		frNS = append(frNS, map[string]string{})
		frNSF = append(frNSF, map[string]string{})
		frLocalTargets = append(frLocalTargets, map[string]string{})
		frPreImp = append(frPreImp, map[string]string{})
		frPreImpF = append(frPreImpF, map[string]string{})
		frPreNS = append(frPreNS, map[string]string{})
		frPreNSF = append(frPreNSF, map[string]string{})
	}
	frPop := func() {
		if len(frShadows) == 0 {
			return
		}
		frShadows = frShadows[:len(frShadows)-1]
		frTypeShadows = frTypeShadows[:len(frTypeShadows)-1]
		frImp = frImp[:len(frImp)-1]
		frImpF = frImpF[:len(frImpF)-1]
		frNS = frNS[:len(frNS)-1]
		frNSF = frNSF[:len(frNSF)-1]
		frLocalTargets = frLocalTargets[:len(frLocalTargets)-1]
		frPreImp = frPreImp[:len(frPreImp)-1]
		frPreImpF = frPreImpF[:len(frPreImpF)-1]
		frPreNS = frPreNS[:len(frPreNS)-1]
		frPreNSF = frPreNSF[:len(frPreNSF)-1]
	}
	frRequireFree := func() bool {
		for i := len(frShadows) - 1; i >= 0; i-- {
			if frImp[i]["require"] != "" || frNS[i]["require"] != "" {
				return false
			}
			if frShadows[i]["require"] {
				return false
			}
		}
		return !moduleRequireValueBound(ctx)
	}
	frLookupNS := func(name string, typeSpace bool) (target, file string, ok, shadowed bool) {
		nested := frFnNesting > 0
		for i := len(frImp) - 1; i >= 0; i-- {
			if t, found := frLocalTargets[i][name]; found {
				return t, ctx.relFile, true, false
			}
			if t, found := frImp[i][name]; found {
				return t, frImpF[i][name], true, false
			}
			if nested {
				if t, found := frPreImp[i][name]; found {
					return t, frPreImpF[i][name], true, false
				}
			}
			if frNS[i][name] != "" || (nested && frPreNS[i][name] != "") {
				return "", "", false, true
			}
			if typeSpace {
				if frTypeShadows[i][name] {
					return "", "", false, true
				}
			} else if frShadows[i][name] {
				return "", "", false, true
			}
		}
		// A declaration of this file is not shadowing: callers go on to it.
		if typeSpace && moduleTypes[name] || !typeSpace && moduleValues[name] {
			return "", "", false, false
		}
		if side, found := internalTypes[name]; found && typeSpace {
			return side[0], side[1], true, false
		}
		if t, found := internal[name]; found {
			return t, internalFiles[name], true, false
		}
		return "", "", false, false
	}
	frLookup := func(name string) (target, file string, ok, shadowed bool) {
		return frLookupNS(name, false)
	}
	// frNamespace resolves a name bound to a whole module.
	frNamespace := func(name string) (dir, file string, ok bool) {
		nested := frFnNesting > 0
		for i := len(frNS) - 1; i >= 0; i-- {
			if d, found := frNS[i][name]; found {
				return d, frNSF[i][name], true
			}
			if nested {
				if d, found := frPreNS[i][name]; found {
					return d, frPreNSF[i][name], true
				}
			}
			if frImp[i][name] != "" || (nested && frPreImp[i][name] != "") || frShadows[i][name] {
				return "", "", false
			}
		}
		if d, found := namespaces[name]; found {
			return d, namespaceFiles[name], true
		}
		return "", "", false
	}
	// literalModule locates the module named by a literal import or require.
	literalModule := func(spec string) (dir, index, resolved string, found, ok bool) {
		resolved, isExternal := resolveImportPath(spec, fileDir, aliases)
		if isExternal {
			return "", "", "", false, false
		}
		index, dir, found = resolveModuleFile(resolved, ctx.knownFiles)
		if !found {
			dir = factpath.Dir(resolved)
		}
		return dir, index, resolved, found, true
	}
	// useMember records `<module>.<name>` for a module expression.
	// typeName says the member is written as a type's name, so a split export
	// supplies its type. A value expression and `typeof` take the value.
	useMember := func(at *sitter.Node, moduleDir, moduleFile, name string, k tsUseKind, typeName bool) {
		target, file := bindNamespaceExport(moduleDir, moduleFile, name, ctx, sideNote)
		if typeName && ctx.knownFiles[filepath.ToSlash(moduleFile)] {
			if t, f, ok := typeTarget(moduleFile, name); ok {
				target, file = t, f
			}
		}
		add(at, target, file, k)
	}
	// useName records a use of a bare name declared elsewhere or in this file.
	useName := func(at *sitter.Node, name string, typeSpace bool, k tsUseKind) {
		t, file, ok, shadowed := frLookupNS(name, typeSpace)
		switch {
		case shadowed:
		case ok:
			add(at, t, file, k)
		default:
			if target := topElements[name]; target != "" {
				add(at, target, ctx.relFile, k)
			}
		}
	}
	frHarvestLiteralImport := func(n *sitter.Node, named, namedF, ns, nsF map[string]string) {
		if n == nil {
			return
		}
		for i := range n.ChildCount() {
			decl := n.Child(i)
			if kindOf(kinds, decl) != "variable_declarator" {
				continue
			}
			value := decl.ChildByFieldName("value")
			if _, ok := literalRequireSpecifier(kinds, value, src); ok && !frRequireFree() {
				continue
			}
			spec, ok := awaitedOrRequireImportSpecifier(kinds, value, src)
			if !ok {
				continue
			}
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			resolved, isExternal := resolveImportPath(spec, fileDir, aliases)
			if isExternal {
				continue
			}
			idx, dir, found := resolveModuleFile(resolved, ctx.knownFiles)
			if !found {
				dir = factpath.Dir(resolved)
			}
			note := func(f string) {
				if ctx.sideReads == nil {
					return
				}
				f = filepath.ToSlash(f)
				if f != "" && f != filepath.ToSlash(ctx.relFile) {
					ctx.sideReads[f] = true
				}
			}
			switch kindOf(kinds, nameNode) {
			case "identifier":
				local := nodeText(nameNode, src)
				if local == "" {
					continue
				}
				bindCJSRequireIdentifier(local, dir, idx, resolved, found, named, namedF, ns, nsF, func(local, moduleDir, exportName, indexPath, resolved string, foundFile bool) {
					target, file := bindImportedSymbol(moduleDir, indexPath, exportName, resolved, foundFile, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, note)
					if target == "" {
						return
					}
					named[local] = target
					if file != "" {
						namedF[local] = file
					}
				})
			case "object_pattern":
				for _, b := range objectPatternImportBindings(kinds, nameNode, src) {
					if b.local == "" {
						continue
					}
					target, file := bindImportedSymbol(dir, idx, b.export, resolved, found, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, note)
					if target == "" {
						continue
					}
					named[b.local] = target
					if file != "" {
						namedF[b.local] = file
					}
				}
			}
		}
	}
	frBindLiteralImport := func(n *sitter.Node) {
		if n == nil || len(frImp) == 0 {
			return
		}
		i := len(frImp) - 1
		frHarvestLiteralImport(n, frImp[i], frImpF[i], frNS[i], frNSF[i])
	}
	frPrecollectBlock := func(block *sitter.Node) {
		if block == nil || len(frImp) == 0 {
			return
		}
		i := len(frImp) - 1
		for j := range block.NamedChildCount() {
			n := block.NamedChild(j)
			switch kindOf(kinds, n) {
			case "lexical_declaration", "variable_declaration":
				frHarvestLiteralImport(n, frPreImp[i], frPreImpF[i], frPreNS[i], frPreNSF[i])
			}
		}
	}
	hasVar := bytes.Contains(src, []byte("var "))
	var signatureBodies []*sitter.Node // bodies holding overload signatures
	var walk func(n *sitter.Node)
	var path []*sitter.Node // the node being visited and its ancestors
	visit := func(n *sitter.Node) {
		up := path[:len(path)-1]
		kind := kindOf(kinds, n)
		// A computed method name is evaluated outside the parameters.
		// Only methods can have one, so only they pay for the lookup.
		var computed *sitter.Node
		switch kind {
		case "method_definition", "method_signature", "abstract_method_signature":
			if name := n.ChildByFieldName("name"); name != nil && kindOf(kinds, name) == "computed_property_name" {
				computed = name
			}
		}
		walkAfterName := func() {
			for i := range n.ChildCount() {
				if child := n.Child(i); !tsSameNode(child, computed) {
					walk(child)
				}
			}
		}
		if tsIsFunctionLike(kind) {
			walk(computed)
			frFnNesting++
			frPush(tsFunctionParamNames(kinds, n, src)...)
			top := len(frShadows) - 1
			if own := n.ChildByFieldName("name"); own != nil && (kind == "function_expression" || kind == "generator_function") &&
				(len(up) == 0 || kindOf(kinds, up[len(up)-1]) != "export_statement") {
				frShadows[top][nodeText(own, src)] = true
			}
			if hasVar {
				for _, name := range tsHoistedVarNames(kinds, n, src) {
					frShadows[top][name] = true
				}
			}
			for _, name := range tsTypeBindings(kinds, n, src) {
				frTypeShadows[top][name] = true
			}
			if spec, pattern, ok := tsThenImport(kinds, n, up, src); ok {
				if dir, index, resolved, found, ok := literalModule(spec); ok {
					switch kindOf(kinds, pattern) {
					case "identifier":
						frNS[top][nodeText(pattern, src)] = dir
						frNSF[top][nodeText(pattern, src)] = namespaceFileProvenance(index, resolved, found)
					case "object_pattern":
						for _, b := range objectPatternImportBindings(kinds, pattern, src) {
							target, file := bindImportedSymbol(dir, index, b.export, resolved, found, ctx.readSrc, aliases, ctx.knownFiles, ctx.exportCache, sideNote)
							if b.local != "" && target != "" {
								frImp[top][b.local] = target
								frImpF[top][b.local] = file
							}
						}
					}
				}
			}
			walkAfterName()
			frPop()
			frFnNesting--
			return
		}
		if names := tsTypeBindings(kinds, n, src); len(names) > 0 {
			// The names live for this subtree only. The frame shadows nothing else.
			frPush()
			for _, name := range names {
				frTypeShadows[len(frTypeShadows)-1][name] = true
			}
			defer frPop()
		}
		if kind == "class" && (len(up) == 0 || kindOf(kinds, up[len(up)-1]) != "export_statement") {
			if own := n.ChildByFieldName("name"); own != nil {
				frPush(nodeText(own, src))
				frTypeShadows[len(frTypeShadows)-1][nodeText(own, src)] = true
				defer frPop()
			}
		}
		if (kind == "function_signature" || kind == "method_signature") && len(up) > 0 {
			body := up[len(up)-1]
			if len(up) > 1 && kindOf(kinds, body) == "export_statement" {
				body = up[len(up)-2]
			}
			switch kindOf(kinds, body) {
			case "program", "statement_block", "class_body":
				signatureBodies = append(signatureBodies, body)
			}
		}
		switch kind {
		case "function_signature", "method_signature", "abstract_method_signature":
			// Its parameters hide outer names in `typeof` within the signature, but
			// not in the name or in the type parameters' defaults and constraints.
			typeParams := n.ChildByFieldName("type_parameters")
			walk(computed)
			walk(typeParams)
			frPush(tsFunctionParamNames(kinds, n, src)...)
			for i := range n.ChildCount() {
				if child := n.Child(i); !tsSameNode(child, computed) && !tsSameNode(child, typeParams) {
					walk(child)
				}
			}
			frPop()
			return
		}
		if kind == "catch_clause" {
			frPush(tsPatternBindingNames(kinds, n, src)...)
			for i := range n.ChildCount() {
				walk(n.Child(i))
			}
			frPop()
			return
		}
		if kind == "statement_block" || kind == "switch_body" {
			scopeNames := tsBlockLexicalNames(kinds, n, src)
			for name := range moduleBlockTargets[n.StartByte()] {
				scopeNames = append(scopeNames, name)
			}
			frPush(scopeNames...)
			if targets := moduleBlockTargets[n.StartByte()]; targets != nil {
				frLocalTargets[len(frLocalTargets)-1] = targets
			}
			if len(frTypeShadows) > 0 {
				for _, name := range tsBlockTypeNames(kinds, n, src) {
					if name != "" {
						frTypeShadows[len(frTypeShadows)-1][name] = true
					}
				}
			}
			frPrecollectBlock(n)
			for i := range n.ChildCount() {
				walk(n.Child(i))
			}
			frPop()
			return
		}
		if kind == "for_statement" || kind == "for_in_statement" {
			// The lexical head binding is already in scope (and in its TDZ) while a
			// for..of/in RHS is evaluated. Walk the RHS once under that scope.
			loopNames := tsLoopLexicalNames(kinds, n, src)
			if len(loopNames) > 0 {
				frPush(loopNames...)
			}
			var iterable *sitter.Node
			if kind == "for_in_statement" {
				iterable = n.ChildByFieldName("right")
				walk(iterable)
			}
			for i := range n.ChildCount() {
				child := n.Child(i)
				if !tsSameNode(child, iterable) {
					walk(child)
				}
			}
			if len(loopNames) > 0 {
				frPop()
			}
			return
		}
		if kind == "lexical_declaration" || kind == "variable_declaration" {
			if len(frShadows) == 0 {
				frPush()
			}
			frBindLiteralImport(n)
		}
		switch kind {
		case "import_statement":
			return // binding sites, not uses
		case "variable_declarator":
			// `const { a, b: c } = ns` reads the module's a and b.
			value, pattern := n.ChildByFieldName("value"), n.ChildByFieldName("name")
			if value != nil && pattern != nil && kindOf(kinds, value) == "identifier" && kindOf(kinds, pattern) == "object_pattern" {
				if dir, file, ok := frNamespace(nodeText(value, src)); ok {
					for _, b := range objectPatternImportBindings(kinds, pattern, src) {
						useMember(n, dir, file, b.export, tsUseValue, false)
						if len(uses) > 0 {
							uses[len(uses)-1].only = b.local
						}
					}
				}
			}
		case "export_clause":
			// `export { a } from './y'` names y's exports, not this file's bindings.
			if p := n.Parent(); p != nil && p.ChildByFieldName("source") != nil {
				return
			}
		case "nested_type_identifier":
			// `ns.T`, `Imported.Member`: the leftmost name is what this file binds.
			module, name := n.ChildByFieldName("module"), n.ChildByFieldName("name")
			root := module
			for root != nil && root.NamedChildCount() > 0 {
				root = root.NamedChild(0)
			}
			if root == nil || name == nil {
				return
			}
			if tsSameNode(root, module) {
				if dir, file, ok := frNamespace(nodeText(module, src)); ok {
					useMember(n, dir, file, nodeText(name, src), tsUseType, true)
					return
				}
			}
			useName(n, nodeText(root, src), false, tsUseType)
			return
		case "identifier", "type_identifier", "shorthand_property_identifier":
			// type_identifier covers an imported type/interface used only as an
			// annotation (`repo: Repo`), which is otherwise never an edge.
			// Type aliases/interfaces occupy type space; they must not hide value
			// identifiers such as an imported callable of the same name.
			// A shorthand property is a value reference (`{ helper }`), but a
			// type-only import is not a runtime value and must not be credited there.
			if kind != "shorthand_property_identifier" && tsIsBindingName(kinds, n, up) {
				return
			}
			name := nodeText(n, src)
			if kind == "shorthand_property_identifier" && typeOnlyImportLocals[name] {
				return
			}
			typeSpace := kind == "type_identifier"
			if len(up) > 2 && kindOf(kinds, up[len(up)-1]) == "export_specifier" {
				typeOnly := tsExportIsTypeOnly(kinds, up[len(up)-3], up[len(up)-1], src)
				if !typeOnly && internal[name] != "" && moduleValues[name] != moduleTypes[name] {
					// An import and a declaration of one name: both go out.
					useName(n, name, true, tsUseType)
					useName(n, name, false, tsUseValue)
					return
				}
				// `export type {T}`, `export {type T}`, or passing on a type import.
				typeSpace = typeOnly || typeOnlyImportLocals[name]
			}
			use := tsUseType
			if !typeSpace {
				use = tsValueUseKind(kinds, n, up)
			}
			useName(n, name, typeSpace, use)
			return
		case "member_expression":
			obj := n.ChildByFieldName("object")
			prop := n.ChildByFieldName("property")
			named := prop != nil && kindOf(kinds, prop) == "property_identifier"
			if obj != nil && kindOf(kinds, obj) == "identifier" {
				name := nodeText(obj, src)
				if dir, file, ok := frNamespace(name); ok && named {
					useMember(n, dir, file, nodeText(prop, src), tsValueUseKind(kinds, n, up), false)
					return
				}
				if t, file, ok, shadowed := frLookup(name); ok {
					add(n, t, file, tsValueUseKind(kinds, obj, path)) // Foo.bar on imported Foo marks Foo used
				} else if shadowed {
					// a local value: neither an import nor a declaration of this file
				} else if owner := topElements[name]; owner != "" && named {
					if member := memberElements[owner+"."+nodeText(prop, src)]; member != "" {
						add(n, member, ctx.relFile, tsValueUseKind(kinds, n, up))
					}
				}
			} else if spec, require, ok := tsLiteralModule(kinds, obj, src); ok && named && (!require || frRequireFree()) {
				// `import('./x').T`, `(await import('./x')).y`, `require('./x').y`
				if nodeText(prop, src) != "then" {
					if dir, index, resolved, found, ok := literalModule(spec); ok {
						// The grammar reads the type `import('x').T` as a member expression.
						k := tsValueUseKind(kinds, n, up)
						useMember(n, dir, namespaceFileProvenance(index, resolved, found), nodeText(prop, src), k, k == tsUseType && !tsInTypeQuery(kinds, up))
					}
				}
			}
			for i := range n.ChildCount() {
				walk(n.Child(i))
			}
			return
		case "jsx_opening_element", "jsx_self_closing_element":
			if nameNode := n.ChildByFieldName("name"); nameNode != nil {
				tag := ""
				switch kindOf(kinds, nameNode) {
				case "identifier":
					tag = nodeText(nameNode, src)
					if tsIsIntrinsicTag(tag) {
						tag, nameNode = "", nil
					}
				case "jsx_namespace_name":
					nameNode = nil
				}
				bound := nameNode == nil
				if nameNode != nil && tag == "" {
					// `<A.B/>` names whatever A is where the tag is written.
					bound = true
					root := nameNode
					for root.NamedChildCount() > 0 {
						root = root.NamedChild(0)
					}
					obj, prop := nameNode.ChildByFieldName("object"), nameNode.ChildByFieldName("property")
					if dir, file, ok := frNamespace(nodeText(root, src)); ok {
						if prop != nil && tsSameNode(obj, root) {
							useMember(n, dir, file, nodeText(prop, src), tsUseCall, false)
						}
					} else if t, file, ok, shadowed := frLookup(nodeText(root, src)); ok && !shadowed {
						add(n, t, file, tsUseCall)
					}
				}
				if tag != "" {
					if t, file, ok, shadowed := frLookup(tag); shadowed {
						bound = true
					} else if ok {
						add(n, t, file, tsUseCall)
						bound = true
					} else if target := topElements[tag]; target != "" {
						add(n, target, ctx.relFile, tsUseCall)
						bound = true
					}
				}
				// A tag bound by a package import names nothing in this repository.
				if !bound && tag != "" && !externalLocals[tag] {
					add(n, resolveJSXTag(tag, ctx.dir, internal), jsxTagFile(tag, internalFiles, ctx.localNames, ctx.relFile), tsUseCall)
				}
			}
			for i := range n.ChildCount() {
				walk(n.Child(i))
			}
			return
		case "new_expression":
			ctor := n.ChildByFieldName("constructor")
			if ctor != nil && kindOf(kinds, ctor) == "identifier" {
				name := nodeText(ctor, src)
				if target, file, ok, shadowed := frLookup(name); shadowed {
					// A lexical binding that is not an import blocks any outer lookup.
				} else if ok {
					add(ctor, target, file, tsUseCall)
				} else if target := ctx.localTargets[name]; target != "" {
					add(ctor, target, ctx.relFile, tsUseCall)
				} else if ctx.localNames[name] {
					add(ctor, ctx.dir+"."+name, ctx.relFile, tsUseCall)
				}
			}
		case "call_expression":
			// A bare callee and identifier arguments are USE positions (never
			// declarations), so it is safe to resolve them same-module as well as via
			// imports. This catches module-scope calls the per-function walk cannot see
			// (`startSession()` at file top level) and functions passed as values
			// (`connect(mapStateToProps, actions)`, HOC/callback wiring) — otherwise a
			// symbol used only that way is falsely reported dead.
			if fn := n.ChildByFieldName("function"); fn != nil && kindOf(kinds, fn) == "identifier" {
				name := nodeText(fn, src)
				if t, file, ok, shadowed := frLookup(name); shadowed {
					// lexical binding: never fall back to sibling-file symbols
				} else if ok {
					add(fn, t, file, tsUseCall)
				} else if target := ctx.localTargets[name]; target != "" {
					add(fn, target, ctx.relFile, tsUseCall)
				} else if ctx.localNames[name] {
					add(fn, ctx.dir+"."+name, ctx.relFile, tsUseCall)
				} else if ctx.virtualNames[name] {
					add(fn, ctx.dir+"."+name, "", tsUseCall)
				} else if ctx.isNuxt && !externalLocals[name] {
					// Retain an unresolved Nuxt call as an auto-import candidate. The
					// configured Nuxt oracle later binds only unique exports from visible
					// composables/utils directories; ordinary module names still do not
					// fall back to arbitrary same-directory declarations.
					add(fn, ctx.dir+"."+name, "", tsUseCall)
				} else if ctx.scriptMode && !externalLocals[name] {
					add(fn, resolveLocalOrImport(name, ctx.dir, internal), callFile(name), tsUseCall)
				}
			}
			if args := n.ChildByFieldName("arguments"); args != nil {
				for i := range args.ChildCount() {
					if a := args.Child(i); kindOf(kinds, a) == "identifier" {
						name := nodeText(a, src)
						if t, file, ok, shadowed := frLookup(name); shadowed {
							// lexical binding: never fall back to sibling-file symbols
						} else if ok {
							add(a, t, file, tsUseValue)
						} else if target := ctx.localTargets[name]; target != "" {
							add(a, target, ctx.relFile, tsUseValue)
						} else if ctx.localNames[name] {
							add(a, ctx.dir+"."+name, ctx.relFile, tsUseValue)
						} else if ctx.virtualNames[name] {
							add(a, ctx.dir+"."+name, "", tsUseValue)
						} else if ctx.isNuxt && !externalLocals[name] {
							add(a, ctx.dir+"."+name, "", tsUseValue)
						} else if ctx.scriptMode && !externalLocals[name] {
							add(a, resolveLocalOrImport(name, ctx.dir, internal), callFile(name), tsUseValue)
						}
					}
				}
			}
			for i := range n.ChildCount() {
				walk(n.Child(i))
			}
			return
		}
		for i := range n.ChildCount() {
			walk(n.Child(i))
		}
	}
	walk = func(n *sitter.Node) {
		if n == nil {
			return
		}
		path = append(path, n)
		visit(n)
		path = path[:len(path)-1]
	}
	walk(root)
	tsAddOverloadSpans(kinds, signatureBodies, src, ctx.spans)

	var module tsUseSet
	var inElements map[tsUseKey]bool
	if ctx.spans != nil && kind == facts.KindFileRef {
		module, inElements = attributeUses(ctx.elements, ctx.spans.all, uses)
	} else {
		for _, u := range uses {
			module.add(tsUseKey{u.target, u.file}, u.kind)
		}
	}
	// Re-exports and default imports name a target without a use site. A
	// re-export is module-level code; a default import matters only when no
	// use of it was seen at all.
	for i, t := range reexports {
		k := tsUseValue
		if typeReexports[i] && !javaScript {
			k = tsUseType
		}
		module.add(tsUseKey{t.Target, t.TargetFile}, k)
	}
	for _, t := range typeReexportSides {
		k := tsUseType
		if javaScript {
			k = tsUseValue
		}
		module.add(tsUseKey{t.Target, t.TargetFile}, k)
	}
	for _, t := range defaultRefs {
		k := tsUseKey{t.Target, t.TargetFile}
		if !inElements[k] {
			module.add(k, tsUseValue)
		}
	}
	if len(module.order) == 0 {
		return nil
	}
	targets := make([]facts.Relation, 0, len(module.order))
	for _, k := range module.order {
		rel := facts.RelCalls
		if kind == facts.KindFileRef {
			rel = module.kinds[k].relation()
		}
		targets = append(targets, facts.Relation{Kind: rel, Target: k.target, TargetFile: k.file})
	}
	return []facts.Fact{{
		Kind:      kind,
		Name:      ctx.relFile,
		File:      ctx.relFile,
		Line:      1,
		Props:     map[string]any{"language": "typescript"},
		Relations: targets,
	}}
}

func ensureFileRef(ff []facts.Fact, relFile string) []facts.Fact {
	relFile = filepath.ToSlash(relFile)
	for _, f := range ff {
		if (f.Kind == facts.KindFileRef || f.Kind == facts.KindTestRef) && filepath.ToSlash(f.Name) == relFile {
			return ff
		}
	}
	return append(ff, facts.Fact{
		Kind:  facts.KindFileRef,
		Name:  relFile,
		File:  relFile,
		Line:  1,
		Props: map[string]any{"language": "typescript"},
	})
}

// tsTestSuffixes are the co-located TypeScript test/spec suffixes that
// config.Default().TestGlobs matches. Kept in one place so isTSTestFile and any
// future glob check agree.
var tsTestSuffixes = []string{
	".test.ts", ".test.tsx", ".spec.ts", ".spec.tsx",
	".test.js", ".test.jsx", ".spec.js", ".spec.jsx",
	".test.mjs", ".spec.mjs", ".test.cjs", ".spec.cjs",
	".test.mts", ".spec.mts", ".test.cts", ".spec.cts",
}

// emberTestSuffixes are Ember's hyphenated test suffixes, valid ONLY under a
// tests/ directory segment — ember-cli generates and qunit discovers
// tests/**/*-test.*, but a bare hyphenated suffix outside tests/ can collide
// with production code (an experimentation util named ab-test.ts). Mirrors
// config.Default().TestGlobs' "**/tests/**/*-test.*" entries.
var emberTestSuffixes = []string{"-test.ts", "-test.js", "-test.gts", "-test.gjs"}

// isTSTestFile reports whether a repo-relative path is a TypeScript test/spec file.
// The dotted convention reserves its suffixes everywhere, so — like Go's
// *_test.go — no production file can legally collide; the Ember convention is
// reserved only inside tests/, so the directory is demanded there.
func isTSTestFile(relFile string) bool {
	for _, suffix := range tsTestSuffixes {
		if strings.HasSuffix(relFile, suffix) {
			return true
		}
	}
	for _, suffix := range emberTestSuffixes {
		if strings.HasSuffix(relFile, suffix) {
			for _, seg := range strings.Split(filepath.ToSlash(relFile), "/") {
				if seg == "tests" {
					return true
				}
			}
		}
	}
	return false
}

// ExtractTestRefs implements plugin.TestRefExtractor. It parses *.test.ts(x) /
// *.spec.ts(x) files for the SOLE purpose of capturing their outbound references
// into production code, emitting one facts.KindTestRef fact per file that carries
// only RelCalls edges — no symbols. A production symbol exercised only by its test
// therefore keeps an incoming edge and is no longer mis-reported as dead, while no
// symbol/module/route explainer is affected.
//
// tsextractor already implements plugin.FileOwner (for production caching), so
// runTestRefExtractors scopes the handoff to isTypeScriptFile — which owns non-test
// TS files too. We therefore still filter to test paths here, exactly as
// goextractor and rubyextractor do.
//
// Targets are resolved with the SAME production resolvers the file-ref pass uses
// (collectTSFileRefs → resolveImportPath / resolveLocalOrImport / resolveJSXTag), so
// every target is fully qualified ("<dir>.<name>") and orphans' lastSeg folding
// stays a safety net rather than the primary match — emitting bare names instead
// would rescue unrelated same-named symbols. Path aliases ARE reconstructed so
// "@/…"-imported helpers still resolve. prodFiles seeds knownFiles and on-demand
// reads so a default import can bind the proven default export (gts/gjs included)
// instead of the unresolved ".default" spelling.
func (e *TSExtractor) ExtractTestRefs(ctx context.Context, repoPath string, files, prodFiles []string) ([]facts.Fact, error) {
	inputScope := e.inputScope
	var testFiles []string
	for _, relFile := range files {
		if isTSTestFile(relFile) {
			testFiles = append(testFiles, relFile)
		}
	}
	if len(testFiles) == 0 {
		return nil, nil
	}

	aliasRoots := collectTSAliasRoots(ctx, repoPath, inputScope)
	if detectSvelteKit(ctx, repoPath, inputScope) {
		aliasRoots = withSvelteKitAliasFallbacks(ctx, repoPath, aliasRoots, inputScope)
	}
	if detectNuxt(ctx, repoPath, inputScope) {
		aliasRoots = withNuxtAliasFallbacks(ctx, repoPath, aliasRoots, collectNuxtPackages(ctx, repoPath, inputScope), inputScope)
	}

	knownFiles := make(map[string]bool, len(prodFiles))
	for _, f := range prodFiles {
		if isTypeScriptFile(f) {
			knownFiles[filepath.ToSlash(f)] = true
		}
	}
	exportCache := newNamedExportCache()
	readSrc := func(rel string) []byte {
		if rel == "" {
			return nil
		}
		b, err := inputScope.ReadFile(filepath.Join(repoPath, rel))
		if err != nil {
			return nil
		}
		return b
	}

	perFile := parallel.MapFiles(ctx, testFiles, func(relFile string) []facts.Fact {
		src, err := inputScope.ReadFile(filepath.Join(repoPath, relFile))
		if err != nil {
			log.Printf("[ts-extractor] error reading test file %s: %v", relFile, err)
			return nil
		}
		if isMinifiedSource(src) {
			return nil
		}
		return e.testRefsFromFile(src, relFile, aliasesForDir(aliasRoots, factpath.Dir(relFile)), knownFiles, readSrc, exportCache)
	})

	var out []facts.Fact
	for _, ff := range perFile {
		out = append(out, ff...)
	}
	return out, nil
}

// testRefsFromFile parses one TS test file and returns its single KindTestRef fact
// (or nil when it references nothing), reusing collectTSFileRefs' walk.
func (e *TSExtractor) testRefsFromFile(src []byte, relFile string, aliases map[string]tsAlias, knownFiles map[string]bool, readSrc func(string) []byte, exportCache *namedExportCache) []facts.Fact {
	isTSX := strings.HasSuffix(relFile, ".tsx") || strings.HasSuffix(relFile, ".jsx")
	kinds := tsKindsFor(isTSX)

	lang := typescript.LanguageTypescript()
	if isTSX {
		lang = typescript.LanguageTSX()
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(lang)); err != nil {
		return nil
	}
	tree := parseSourceForFile(parser, src, relFile)
	defer tree.Close()

	ctx := &extractCtx{
		src:         src,
		relFile:     relFile,
		dir:         factpath.Dir(relFile),
		isTSX:       isTSX,
		aliases:     aliases,
		knownFiles:  knownFiles,
		readSrc:     readSrc,
		exportCache: exportCache,
	}
	return e.collectTSFileRefs(kinds, tree.RootNode(), ctx, aliases, facts.KindTestRef)
}

// resolveLocalOrImport resolves a bare name used in a value/call position to its
// canonical symbol target: the imported binding when it is one, otherwise the
// same-module declaration "<dir>.<name>". A name that matches neither yields a target
// no symbol fact will match (harmless), so this only ever adds real references.
func resolveLocalOrImport(name, dir string, internal map[string]string) string {
	if t, ok := internal[name]; ok {
		return t
	}
	return dir + "." + name
}

// tsIsIntrinsicTag reports a tag JSX passes on as a string: it names no binding.
func tsIsIntrinsicTag(tag string) bool {
	return tag != "" && (tag[0] >= 'a' && tag[0] <= 'z' || strings.Contains(tag, "-"))
}

// resolveJSXTag resolves a plain component tag nothing in scope binds, or "" when
// the name could not be a component. Qualified tags are resolved by the caller,
// which knows what their root is where they are written.
func resolveJSXTag(name, dir string, internal map[string]string) string {
	if t, ok := internal[name]; ok {
		return t
	}
	if isComponentName(name) {
		return dir + "." + name
	}
	return ""
}

func jsxTagFile(name string, internalFiles map[string]string, localNames map[string]bool, relFile string) string {
	if f := internalFiles[name]; f != "" {
		return f
	}
	if localNames[name] {
		return relFile
	}
	return ""
}

// resolveJSXCall binds a JSX tag in a function body to a source-proven callee.
// Intrinsic lowercase tags, unimported PascalCase names, and member tags without
// a namespace import are left unbound rather than guessed.
func resolveJSXCall(kinds *tsutil.KindTable, nameNode *sitter.Node, src []byte, dir string, importMap, importFiles map[string]string, localNames map[string]bool, relFile string, shadowed func(string) bool, ctx *extractCtx, lookup func(string) (string, string, bool)) (string, string) {
	switch kindOf(kinds, nameNode) {
	case "identifier":
		name := nodeText(nameNode, src)
		if !isComponentName(name) {
			return "", ""
		}
		if lookup != nil {
			if target, file, ok := lookup(name); ok {
				return target, file
			}
		}
		if shadowed != nil && shadowed(name) {
			return "", ""
		}
		if lookup == nil {
			if target, ok := importMap[name]; ok {
				return target, importFiles[name]
			}
		}
		if localNames[name] {
			return dir + "." + name, relFile
		}
		return "", ""
	case "member_expression", "nested_identifier":
		obj := nameNode.ChildByFieldName("object")
		if obj == nil && nameNode.ChildCount() > 0 {
			obj = nameNode.Child(0)
		}
		prop := nameNode.ChildByFieldName("property")
		if obj == nil || prop == nil || kindOf(kinds, obj) != "identifier" {
			return "", ""
		}
		root := nodeText(obj, src)
		if shadowed != nil && shadowed(root) {
			return "", ""
		}
		if ctx != nil {
			if nsDir, ok := ctx.nsDirs[root]; ok {
				exportName := nodeText(prop, src)
				return bindNamespaceExport(nsDir, ctx.nsIndex[root], exportName, ctx, func(f string) {
					if ctx.sideReads == nil {
						return
					}
					f = filepath.ToSlash(f)
					if f != "" && f != filepath.ToSlash(ctx.relFile) {
						ctx.sideReads[f] = true
					}
				})
			}
		}
	}
	return "", ""
}

// tsBodyMetrics accumulates per-function complexity signals during the single
// body walk — mirrors the Go/Python/Ruby/Swift/Kotlin extractors.
type tsBodyMetrics struct {
	loopDepth          int             // max loop nesting depth
	scalingLoopDepth   int             // max nesting counting only unbounded (input-scaling) loops
	loopCount          int             // number of loop constructs (syntactic + array-method callbacks)
	decisions          int             // decision points (cyclomatic = 1 + decisions)
	callsInLoop        []string        // distinct call targets invoked at loop depth >= 1
	inLoopSeen         map[string]bool // dedup set for callsInLoop
	callsInScalingLoop []string        // distinct call targets invoked at scaling (unbounded) depth >= 1
	inScalingSeen      map[string]bool // dedup set for callsInScalingLoop
	recursive          bool            // body directly calls the enclosing function
	ioDirect           bool            // body directly invokes a network/file I/O primitive
	fieldsWritten      []string        // distinct `this.<name>` targets the body assigns to
	writeSeen          map[string]bool // dedup set for fieldsWritten
}

// tsIterators are array/collection methods whose callback runs once per element —
// i.e. a loop. A function/arrow argument to a method NOT in this set (setTimeout,
// addEventListener, .then/.catch, JSX event handlers, useEffect) runs once or
// later and is not treated as a loop. Aggregate-or-iterate names (some/every/find)
// are safe to include because a callback must be present before any counts.
var tsIterators = map[string]bool{
	"map": true, "forEach": true, "filter": true, "flatMap": true,
	"reduce": true, "reduceRight": true, "some": true, "every": true,
	"find": true, "findIndex": true, "findLast": true, "findLastIndex": true,
	"sort": true, "flat": true, "group": true, "partition": true,
}

// tsCheapMethods are obviously-cheap methods that are not I/O. No-arg-ish method
// calls to these inside loops are not recorded in calls_in_loop, keeping it focused
// (the analyzer's keyword gate is the real precision filter).
var tsCheapMethods = map[string]bool{
	"toString": true, "push": true, "pop": true, "shift": true, "unshift": true,
	"slice": true, "splice": true, "join": true, "concat": true, "includes": true,
	"indexOf": true, "length": true, "trim": true, "split": true, "replace": true,
	"keys": true, "values": true, "entries": true, "then": true, "catch": true,
	"finally": true, "bind": true, "call": true, "apply": true, "has": true,
	"get": true, "set": true, "add": true, "delete": true, "toFixed": true,
	"map": true, "forEach": true, "filter": true, "reduce": true, "sort": true,
	"toLowerCase": true, "toUpperCase": true, "toLocaleLowerCase": true,
	"toLocaleUpperCase": true, "startsWith": true, "endsWith": true,
	"charAt": true, "padStart": true, "padEnd": true, "repeat": true,
	// Date / number formatters — cheap per-row work, not I/O.
	"toLocaleDateString": true, "toLocaleString": true, "toLocaleTimeString": true,
	"toISOString": true, "getTime": true, "getFullYear": true, "getMonth": true,
	"getDate": true, "getHours": true, "getMinutes": true, "getDay": true,
}

// --- Network/file I/O primitive detection (seeds the performs_io closure) ---
//
// A body is tagged io_direct when it directly invokes an I/O primitive. Detection
// is syntactic (no type inference), matching three shapes: a bare global callee
// (fetch), a member call on a known receiver (axios.get, fs.readFile), or a call to
// a local binding imported from a network module (e.g. a `request` helper default-
// exported from a `.../lib/network/request` module). The io_direct flag is then
// propagated transitively into performs_io by computeTSPerformsIO, mirroring Swift.

// tsIOCallNames are bare-identifier callees that are unambiguous network/file I/O.
var tsIOCallNames = map[string]bool{
	"fetch": true, "axios": true, "importScripts": true,
}

// tsIOReceivers are receiver root tokens whose method calls are I/O regardless of the
// method name (axios.get, http.request, https.get, fs.readFile). Matched against the
// first dotted segment of the receiver, so `fs.promises.readFile` still matches on `fs`.
var tsIOReceivers = map[string]bool{
	"axios": true, "http": true, "https": true, "fs": true,
}

// tsIOMemberMethods are method names that denote I/O regardless of receiver.
var tsIOMemberMethods = map[string]bool{
	"sendBeacon": true, // navigator.sendBeacon

	// ORM query methods (Prisma, TypeORM, Drizzle) — a real DB round-trip.
	//
	// These seed io_direct, which computeTSPerformsIO then propagates transitively into
	// performs_io. That is the whole point: a direct in-loop `prisma.post.findMany()` was
	// already caught by the analyzer's own name list, but a REPOSITORY WRAPPER
	// around it was not — the wrapper invokes no network primitive, so it was never
	// io_direct, so it was never performs_io, so a per-iteration call to it was invisible.
	//
	// The names mirror perf.tsExpensiveMethods exactly, and for the same reason: they are
	// distinctive multi-word ORM names. The generic single verbs (find/fetch/update/save)
	// are deliberately ABSENT — frontend TS reuses them for in-memory helpers
	// (updateState, findIndex, getFetchAllUpdate), and since almost everything in a
	// frontend module is exported, tagging those as I/O floods the high-severity bucket
	// with false N+1s. That false-positive class is exactly what the TS detector was
	// narrowed to avoid; do not widen this list to the generic verbs.
	"findMany": true, "findFirst": true, "findUnique": true, "findOne": true,
	"createMany": true, "updateMany": true, "deleteMany": true,
	"aggregate": true, "queryRaw": true, "executeRaw": true,
}

// tsIOConstructors are constructor names (new X()) that open a network/stream resource.
var tsIOConstructors = map[string]bool{
	"WebSocket": true, "XMLHttpRequest": true, "EventSource": true,
}

// tsIONetworkPackages are npm packages that are HTTP clients — a call to a binding
// imported from one of these is I/O. Matched against the first path segment (the
// package name), so `got`/`ky` cannot false-match `forgot`/`sky`.
var tsIONetworkPackages = map[string]bool{
	"axios": true, "node-fetch": true, "cross-fetch": true, "isomorphic-fetch": true,
	"ky": true, "got": true, "superagent": true, "undici": true, "phin": true,
}

// tsNonClientModuleBasenames are submodule leaf names that carry types/constants/pure
// helpers rather than a request function, so a `.../network/types` or `.../network/utils`
// path must NOT qualify as an I/O sink even though it has a `network` segment (e.g. a
// redux-tools `network/types` module exports pure action-status helpers like `resolved`).
var tsNonClientModuleBasenames = map[string]bool{
	"types": true, "type": true, "constants": true, "const": true,
	"errors": true, "error": true, "utils": true, "util": true,
	"helpers": true, "helper": true, "config": true, "schema": true, "middleware": true,
}

// tsIsNetworkModule reports whether an import path denotes a network client — either a
// known HTTP-client package, or a path with a `network` segment (which catches an
// internal `.../lib/network/request` request helper). Paths whose leaf is a types/utils/
// constants submodule are excluded — they carry pure helpers, not a request function.
// Segment/exact matching only, never substring, to avoid collisions.
func tsIsNetworkModule(importPath string) bool {
	segs := strings.Split(importPath, "/")
	if len(segs) == 0 {
		return false
	}
	if tsNonClientModuleBasenames[segs[len(segs)-1]] {
		return false
	}
	if tsIONetworkPackages[segs[0]] {
		return true
	}
	for _, s := range segs {
		if s == "network" {
			return true
		}
	}
	return false
}

// buildIOImportBindings returns the set of local names bound to the DEFAULT or NAMESPACE
// import of a network module — the request-function pattern `import request from
// '.../network/request'` or `import * as net from '.../network'`. A call to one of these
// names, or a member call on one, is treated as direct I/O. Named imports are
// deliberately NOT bound: a network barrel/types module exports pure helpers, error
// classes, and action-status utilities (`resolved`, `NetworkError`, `assignPaginationDefaults`)
// alongside any request function, and binding those mislabels every caller as doing I/O.
// Sibling to buildImportSymbols, which drops external and default imports entirely.
func buildIOImportBindings(kinds *tsutil.KindTable, root *sitter.Node, src []byte) map[string]bool {
	bindings := make(map[string]bool)
	for i := range root.ChildCount() {
		child := root.Child(i)
		if kindOf(kinds, child) != "import_statement" {
			continue
		}
		source := findChildByKind(kinds, child, "string")
		if source == nil {
			continue
		}
		if !tsIsNetworkModule(strings.Trim(nodeText(source, src), `"'`)) {
			continue
		}
		clause := findChildByKind(kinds, child, "import_clause")
		if clause == nil {
			continue
		}
		for j := range clause.ChildCount() {
			spec := clause.Child(j)
			switch kindOf(kinds, spec) {
			case "identifier": // default import: import request from '...'
				bindings[nodeText(spec, src)] = true
			case "namespace_import": // import * as net from '...'
				if id := findChildByKind(kinds, spec, "identifier"); id != nil {
					bindings[nodeText(id, src)] = true
				}
			}
		}
	}
	return bindings
}

// tsCalleeRoot returns the first dotted segment of a member-expression receiver text
// (`fs.promises` → `fs`, `axios` → `axios`), for matching against tsIOReceivers / bindings.
func tsCalleeRoot(recv string) string {
	if i := strings.IndexByte(recv, '.'); i >= 0 {
		return recv[:i]
	}
	return recv
}

// tsIsIOCall reports whether a call_expression directly performs network/file I/O:
// a bare global primitive (fetch) or network-imported binding (request); or a member
// call on a known I/O receiver (axios.get, fs.readFile), a network-imported binding, or
// an I/O method name (navigator.sendBeacon).
func tsIsIOCall(kinds *tsutil.KindTable, call *sitter.Node, src []byte, ioBindings map[string]bool) bool {
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return false
	}
	if kindOf(kinds, fn) == "identifier" {
		name := nodeText(fn, src)
		return tsIOCallNames[name] || ioBindings[name]
	}
	if recv, prop := tsMemberCall(kinds, call, src); prop != "" {
		root := tsCalleeRoot(recv)
		return tsIOReceivers[root] || ioBindings[root] || tsIOMemberMethods[prop]
	}
	return false
}

// tsIsFunctionLike reports whether a node introduces a function scope (a deferred
// body). Calls inside such a body are decoupled from the enclosing loops.
func tsIsFunctionLike(kind string) bool {
	switch kind {
	case "arrow_function", "function_expression", "function_declaration",
		"function", "generator_function", "generator_function_declaration",
		"method_definition":
		return true
	}
	return false
}

func tsBooleanOp(kinds *tsutil.KindTable, node *sitter.Node) bool {
	for i := range node.ChildCount() {
		switch kindOf(kinds, node.Child(i)) {
		case "&&", "||", "??":
			return true
		}
	}
	return false
}

func tsByteContains(outer, inner *sitter.Node) bool {
	return inner.StartByte() >= outer.StartByte() && inner.EndByte() <= outer.EndByte()
}

// tsIteratorCallback returns the function/arrow callback of an array-iterator call
// (items.map(cb), items.forEach(cb)) — or nil if the call is not an iterator with a
// closure argument.
func tsIteratorCallback(kinds *tsutil.KindTable, call *sitter.Node, src []byte) *sitter.Node {
	fn := call.ChildByFieldName("function")
	if fn == nil || kindOf(kinds, fn) != "member_expression" {
		return nil
	}
	prop := fn.ChildByFieldName("property")
	if prop == nil || !tsIterators[nodeText(prop, src)] {
		return nil
	}
	args := call.ChildByFieldName("arguments")
	if args == nil {
		return nil
	}
	for i := range args.ChildCount() {
		switch c := args.Child(i); kindOf(kinds, c) {
		case "arrow_function", "function_expression", "function":
			return c
		}
	}
	return nil
}

// tsMemberCall returns the receiver text and property name of a method call whose
// callee is a member_expression (`obj.method()` → "obj", "method"), for recording
// in-loop calls on unknown receivers. Returns "" property if not a member call.
func tsMemberCall(kinds *tsutil.KindTable, call *sitter.Node, src []byte) (recv, prop string) {
	fn := call.ChildByFieldName("function")
	if fn == nil || kindOf(kinds, fn) != "member_expression" {
		return "", ""
	}
	p := fn.ChildByFieldName("property")
	if p == nil {
		return "", ""
	}
	prop = nodeText(p, src)
	if o := fn.ChildByFieldName("object"); o != nil {
		recv = nodeText(o, src)
	}
	return recv, prop
}

// tsBodyWalker walks a function/method body once, collecting call-edge relations
// and (when metrics != nil) per-function complexity signals.
type tsBodyWalker struct {
	src []byte
	// kinds names node types for the grammar this file was parsed with. A field is
	// safe here, unlike on TSExtractor, because a walker belongs to one parse;
	// TSExtractor is shared across the goroutines parallel.MapFiles runs.
	kinds               *tsutil.KindTable
	dir, className      string
	importMap           map[string]string
	importFiles         map[string]string
	localNames          map[string]bool
	relFile             string
	ctx                 *extractCtx
	ioBindings          map[string]bool
	selfName, selfShort string
	metrics             *tsBodyMetrics
	loopDepth           int
	scalingDepth        int // current nesting counting only input-scaling (unbounded) loops
	// repeatDepth counts the enclosing loops that run a non-constant number of times. It
	// differs from scalingDepth for `while (true)`, which adds no factor of n but whose
	// body still runs many times — so a query inside it is still an N+1 candidate.
	repeatDepth      int
	rels             []facts.Relation
	seen             map[string]bool
	shadows          []map[string]bool
	importScopes     []map[string]string
	importFileScopes []map[string]string
	nsScopes         []map[string]string
	nsFileScopes     []map[string]string
	preImportScopes  []map[string]string
	preImportFiles   []map[string]string
	preNSScopes      []map[string]string
	preNSFiles       []map[string]string
	fnNesting        int
	fnBase           int
}

func (w *tsBodyWalker) pushShadowScope(names ...string) {
	scope := map[string]bool{}
	for _, n := range names {
		if n != "" {
			scope[n] = true
		}
	}
	w.shadows = append(w.shadows, scope)
	w.importScopes = append(w.importScopes, map[string]string{})
	w.importFileScopes = append(w.importFileScopes, map[string]string{})
	w.nsScopes = append(w.nsScopes, map[string]string{})
	w.nsFileScopes = append(w.nsFileScopes, map[string]string{})
	w.preImportScopes = append(w.preImportScopes, map[string]string{})
	w.preImportFiles = append(w.preImportFiles, map[string]string{})
	w.preNSScopes = append(w.preNSScopes, map[string]string{})
	w.preNSFiles = append(w.preNSFiles, map[string]string{})
}

func (w *tsBodyWalker) popShadowScope() {
	if len(w.shadows) == 0 {
		return
	}
	w.shadows = w.shadows[:len(w.shadows)-1]
	w.importScopes = w.importScopes[:len(w.importScopes)-1]
	w.importFileScopes = w.importFileScopes[:len(w.importFileScopes)-1]
	w.nsScopes = w.nsScopes[:len(w.nsScopes)-1]
	w.nsFileScopes = w.nsFileScopes[:len(w.nsFileScopes)-1]
	w.preImportScopes = w.preImportScopes[:len(w.preImportScopes)-1]
	w.preImportFiles = w.preImportFiles[:len(w.preImportFiles)-1]
	w.preNSScopes = w.preNSScopes[:len(w.preNSScopes)-1]
	w.preNSFiles = w.preNSFiles[:len(w.preNSFiles)-1]
}

func (w *tsBodyWalker) requireFree() bool {
	return w.nameIsFree("require")
}

func (w *tsBodyWalker) nameIsFree(name string) bool {
	for i := len(w.shadows) - 1; i >= 0; i-- {
		if w.importScopes[i][name] != "" || w.nsScopes[i][name] != "" {
			return false
		}
		if w.shadows[i][name] {
			return false
		}
	}
	if w.importMap[name] != "" {
		return false
	}
	if w.ctx != nil && w.ctx.nsDirs[name] != "" {
		return false
	}
	return !w.localNames[name]
}

func (w *tsBodyWalker) shadowed(name string) bool {
	nested := w.fnNesting > w.fnBase
	for i := len(w.shadows) - 1; i >= 0; i-- {
		if w.importScopes[i][name] != "" || w.nsScopes[i][name] != "" {
			return false
		}
		if nested && (w.preImportScopes[i][name] != "" || w.preNSScopes[i][name] != "") {
			return false
		}
		if w.shadows[i][name] {
			return true
		}
	}
	return false
}

func (w *tsBodyWalker) lookupImport(name string) (string, string, bool) {
	nested := w.fnNesting > w.fnBase
	for i := len(w.importScopes) - 1; i >= 0; i-- {
		if t, ok := w.importScopes[i][name]; ok {
			return t, w.importFileScopes[i][name], true
		}
		if nested {
			if t, ok := w.preImportScopes[i][name]; ok {
				return t, w.preImportFiles[i][name], true
			}
		}
		if w.nsScopes[i][name] != "" || (nested && w.preNSScopes[i][name] != "") {
			return "", "", false
		}
		if w.shadows[i][name] {
			return "", "", false
		}
	}
	if t, ok := w.importMap[name]; ok {
		return t, w.importFiles[name], true
	}
	if w.ctx != nil && w.ctx.localTargets[name] != "" {
		return w.ctx.localTargets[name], w.relFile, true
	}
	if w.localNames[name] {
		return w.dir + "." + name, w.relFile, true
	}
	if w.ctx != nil && w.ctx.externalNames[name] {
		return "", "", true
	}
	if w.ctx != nil && w.ctx.virtualNames[name] {
		// Framework virtual binding: suppress sibling fallback but keep a
		// dangling same-owner name so Nuxt composition can bind a unique target.
		return w.dir + "." + name, "", true
	}
	return "", "", false
}

func (w *tsBodyWalker) resolveCall(call *sitter.Node) (string, string) {
	if call == nil {
		return "", ""
	}
	if fn := call.ChildByFieldName("function"); fn != nil && kindOf(w.kinds, fn) == "member_expression" {
		obj := fn.ChildByFieldName("object")
		prop := fn.ChildByFieldName("property")
		if obj != nil && prop != nil && kindOf(w.kinds, obj) == "identifier" && kindOf(w.kinds, prop) == "property_identifier" {
			recv := nodeText(obj, w.src)
			if dir, idx, ok := w.lookupNamespace(recv); ok && w.ctx != nil {
				exportName := nodeText(prop, w.src)
				return bindNamespaceExport(dir, idx, exportName, w.ctx, func(f string) {
					if w.ctx.sideReads == nil {
						return
					}
					f = filepath.ToSlash(f)
					if f != "" && f != filepath.ToSlash(w.relFile) {
						w.ctx.sideReads[f] = true
					}
				})
			}
		}
	}
	return resolveTSCall(w.kinds, call, w.src, w.dir, w.className, w.importMap, w.importFiles, w.localNames, w.relFile, w.shadowed, w.ctx, w.lookupImport)
}

func (w *tsBodyWalker) lookupNamespace(name string) (dir, index string, ok bool) {
	nested := w.fnNesting > w.fnBase
	for i := len(w.nsScopes) - 1; i >= 0; i-- {
		if d, found := w.nsScopes[i][name]; found {
			return d, w.nsFileScopes[i][name], true
		}
		if nested {
			if d, found := w.preNSScopes[i][name]; found {
				return d, w.preNSFiles[i][name], true
			}
		}
		if w.importScopes[i][name] != "" || (nested && w.preImportScopes[i][name] != "") {
			return "", "", false
		}
		if w.shadows[i][name] {
			return "", "", false
		}
	}
	return "", "", false
}

func (w *tsBodyWalker) lookupRequireValue(name string) (string, string, bool) {
	nested := w.fnNesting > w.fnBase
	for i := len(w.importScopes) - 1; i >= 0; i-- {
		if t, ok := w.importScopes[i][name]; ok {
			return t, w.importFileScopes[i][name], true
		}
		if nested {
			if t, ok := w.preImportScopes[i][name]; ok {
				return t, w.preImportFiles[i][name], true
			}
		}
		if w.nsScopes[i][name] != "" || (nested && w.preNSScopes[i][name] != "") {
			return "", "", false
		}
		if w.shadows[i][name] {
			return "", "", false
		}
	}
	return "", "", false
}

func (w *tsBodyWalker) bindLiteralImportDecl(n *sitter.Node) {
	if n == nil || len(w.importScopes) == 0 {
		return
	}
	i := len(w.importScopes) - 1
	w.harvestLiteralImports(n, w.importScopes[i], w.importFileScopes[i], w.nsScopes[i], w.nsFileScopes[i], true)
}

func (w *tsBodyWalker) precollectBlockImports(block *sitter.Node) {
	if block == nil || len(w.importScopes) == 0 {
		return
	}
	i := len(w.importScopes) - 1
	for j := range block.NamedChildCount() {
		n := block.NamedChild(j)
		switch kindOf(w.kinds, n) {
		case "lexical_declaration", "variable_declaration":
			w.harvestLiteralImports(n, w.preImportScopes[i], w.preImportFiles[i], w.preNSScopes[i], w.preNSFiles[i], false)
		}
	}
}

func (w *tsBodyWalker) harvestLiteralImports(n *sitter.Node, named, namedF, ns, nsF map[string]string, noteUnknown bool) {
	if n == nil {
		return
	}
	for i := range n.ChildCount() {
		decl := n.Child(i)
		if kindOf(w.kinds, decl) != "variable_declarator" {
			continue
		}
		value := decl.ChildByFieldName("value")
		if _, ok := literalRequireSpecifier(w.kinds, value, w.src); ok && !w.requireFree() {
			if noteUnknown {
				w.noteShadowBindings(decl)
			}
			continue
		}
		spec, ok := awaitedOrRequireImportSpecifier(w.kinds, value, w.src)
		if !ok || w.ctx == nil {
			if noteUnknown {
				w.noteShadowBindings(decl)
			}
			continue
		}
		nameNode := decl.ChildByFieldName("name")
		if nameNode == nil {
			if noteUnknown {
				w.noteShadowBindings(decl)
			}
			continue
		}
		resolved, isExternal := resolveImportPath(spec, w.dir, w.ctx.aliases)
		if isExternal {
			if noteUnknown {
				w.noteShadowBindings(decl)
			}
			continue
		}
		idx, dir, found := resolveModuleFile(resolved, w.ctx.knownFiles)
		if !found {
			dir = factpath.Dir(resolved)
		}
		switch kindOf(w.kinds, nameNode) {
		case "identifier":
			local := nodeText(nameNode, w.src)
			if local == "" {
				continue
			}
			bindCJSRequireIdentifier(local, dir, idx, resolved, found, named, namedF, ns, nsF, func(local, moduleDir, exportName, indexPath, resolved string, foundFile bool) {
				target, file := bindImportedSymbol(moduleDir, indexPath, exportName, resolved, foundFile, w.ctx.readSrc, w.ctx.aliases, w.ctx.knownFiles, w.ctx.exportCache, func(f string) {
					if w.ctx.sideReads == nil {
						return
					}
					f = filepath.ToSlash(f)
					if f != "" && f != filepath.ToSlash(w.relFile) {
						w.ctx.sideReads[f] = true
					}
				})
				if target == "" {
					return
				}
				named[local] = target
				if file != "" {
					namedF[local] = file
				}
			})
		case "object_pattern":
			note := func(f string) {
				if w.ctx.sideReads == nil {
					return
				}
				f = filepath.ToSlash(f)
				if f != "" && f != filepath.ToSlash(w.relFile) {
					w.ctx.sideReads[f] = true
				}
			}
			for _, b := range objectPatternImportBindings(w.kinds, nameNode, w.src) {
				if b.local == "" {
					continue
				}
				target, file := bindImportedSymbol(dir, idx, b.export, resolved, found, w.ctx.readSrc, w.ctx.aliases, w.ctx.knownFiles, w.ctx.exportCache, note)
				if target == "" {
					continue
				}
				named[b.local] = target
				if file != "" {
					namedF[b.local] = file
				}
			}
		default:
			if noteUnknown {
				w.noteShadowBindings(decl)
			}
		}
	}
}

func (w *tsBodyWalker) noteShadowBindings(n *sitter.Node) {
	if len(w.shadows) == 0 || n == nil {
		return
	}
	for _, name := range tsPatternBindingNames(w.kinds, n, w.src) {
		if name != "" {
			w.shadows[len(w.shadows)-1][name] = true
			if len(w.importScopes) > 0 {
				delete(w.importScopes[len(w.importScopes)-1], name)
				delete(w.importFileScopes[len(w.importFileScopes)-1], name)
			}
		}
	}
	kind := kindOf(w.kinds, n)
	if kind == "lexical_declaration" || kind == "variable_declaration" || kind == "variable_declarator" {
		for i := range n.ChildCount() {
			w.noteShadowBindings(n.Child(i))
		}
	}
}

func tsFunctionBindingName(kinds *tsutil.KindTable, n *sitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	if id := n.ChildByFieldName("name"); id != nil {
		return nodeText(id, src)
	}
	if id := findChildByKind(kinds, n, "identifier"); id != nil && kindOf(kinds, n) != "arrow_function" {
		return nodeText(id, src)
	}
	return ""
}

func tsFunctionParamNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	var names []string
	addParam := func(node *sitter.Node) {
		names = append(names, tsPatternBindingNames(kinds, node, src)...)
	}
	if params := n.ChildByFieldName("parameters"); params != nil {
		for i := range params.ChildCount() {
			addParam(params.Child(i))
		}
		return names
	}
	if params := findChildByKind(kinds, n, "formal_parameters"); params != nil {
		for i := range params.ChildCount() {
			addParam(params.Child(i))
		}
		return names
	}
	if kindOf(kinds, n) == "arrow_function" {
		if id := n.ChildByFieldName("parameter"); id != nil {
			addParam(id)
		} else if id := findChildByKind(kinds, n, "identifier"); id != nil {
			addParam(id)
		}
	}
	return names
}

func (w *tsBodyWalker) recordCall(target string) {
	if w.metrics == nil || target == "" {
		return
	}
	if target == w.selfName || target == w.selfShort {
		w.metrics.recursive = true
	}
	w.recordInLoop(target)
}

func (w *tsBodyWalker) recordInLoop(target string) {
	if w.metrics == nil || target == "" || w.loopDepth == 0 {
		return
	}
	if w.metrics.inLoopSeen == nil {
		w.metrics.inLoopSeen = make(map[string]bool)
	}
	if !w.metrics.inLoopSeen[target] {
		w.metrics.inLoopSeen[target] = true
		w.metrics.callsInLoop = append(w.metrics.callsInLoop, target)
	}
	// A call inside a loop that repeats a non-constant number of times is an N+1
	// candidate. Only a genuinely constant loop (a literal-receiver iterator, for..of over
	// an array literal) excludes its calls; `while (true)` repeats, so its calls stay
	// candidates even though its depth is discounted from the Big-O exponent.
	if w.repeatDepth > 0 {
		if w.metrics.inScalingSeen == nil {
			w.metrics.inScalingSeen = make(map[string]bool)
		}
		if !w.metrics.inScalingSeen[target] {
			w.metrics.inScalingSeen[target] = true
			w.metrics.callsInScalingLoop = append(w.metrics.callsInScalingLoop, target)
		}
	}
}

func (w *tsBodyWalker) walk(n *sitter.Node) {
	if n == nil {
		return
	}
	kind := kindOf(w.kinds, n)
	if kind == "catch_clause" {
		// Count the catch decision here: this branch returns before the shared
		// cyclomatic switch so lexical catch bindings can shadow for the subtree.
		if w.metrics != nil {
			w.metrics.decisions++
		}
		w.pushShadowScope(tsPatternBindingNames(w.kinds, n, w.src)...)
		for i := range n.ChildCount() {
			w.walk(n.Child(i))
		}
		w.popShadowScope()
		return
	}
	if kind == "statement_block" {
		w.pushShadowScope(tsBlockLexicalNames(w.kinds, n, w.src)...)
		w.precollectBlockImports(n)
		for i := range n.ChildCount() {
			w.walk(n.Child(i))
		}
		w.popShadowScope()
		return
	}
	if kind == "lexical_declaration" || kind == "variable_declaration" {
		if len(w.shadows) == 0 {
			w.pushShadowScope()
		}
		w.bindLiteralImportDecl(n)
	}
	if (kind == "class_declaration" || kind == "class") && len(w.shadows) > 0 {
		if id := n.ChildByFieldName("name"); id != nil {
			w.shadows[len(w.shadows)-1][nodeText(id, w.src)] = true
		}
	}

	// A nested function/arrow definition is a deferred scope: its body runs when the
	// function is called, NOT per-iteration of the enclosing loops — so reset the
	// loop depth for its subtree. This is what stops a React event handler defined
	// inside a `.map(...)` render callback (`onClick={() => handleDelete(x)}`) from
	// being mis-counted as a per-iteration call. The iterator's own callback is
	// handled separately in the call_expression branch (its body walks at +1).
	if tsIsFunctionLike(kind) {
		saved, savedScaling, savedRepeat := w.loopDepth, w.scalingDepth, w.repeatDepth
		if w.metrics != nil {
			w.loopDepth, w.scalingDepth, w.repeatDepth = 0, 0, 0
		}
		if name := tsFunctionBindingName(w.kinds, n, w.src); name != "" && len(w.shadows) > 0 {
			w.shadows[len(w.shadows)-1][name] = true
		}
		w.fnNesting++
		w.pushShadowScope(tsFunctionParamNames(w.kinds, n, w.src)...)
		for i := range n.ChildCount() {
			w.walk(n.Child(i))
		}
		w.popShadowScope()
		w.fnNesting--
		if w.metrics != nil {
			w.loopDepth, w.scalingDepth, w.repeatDepth = saved, savedScaling, savedRepeat
		}
		return
	}

	// Complexity metrics: count decision points so the single body walk doubles as
	// the cyclomatic pass.
	if w.metrics != nil {
		switch kind {
		case "assignment_expression", "augmented_assignment_expression":
			w.metrics.noteFieldWrite(w.kinds, n, w.src)
		case "if_statement", "ternary_expression", "switch_case", "catch_clause":
			w.metrics.decisions++
		case "binary_expression":
			if tsBooleanOp(w.kinds, n) {
				w.metrics.decisions++
			}
		}
	}

	// Syntactic loops: everything in the body runs per iteration. A loop over a literal
	// collection (for..of [a,b,c]) or an infinite while(true)/do..while(true) event/retry
	// loop is bounded — it raises loop_depth but not scaling_loop_depth (the Big-O exponent).
	switch kind {
	case "for_statement", "for_in_statement", "while_statement", "do_statement":
		// The lexical head binding is in scope (and in its TDZ) during for..of/in
		// RHS evaluation. Walk that expression once under the binding, before loop
		// metrics are raised because the RHS executes outside the repeated body.
		// A lexical loop initializer belongs to the loop's environment and stops
		// shadowing after the loop. A statement_block alone misses single-statement
		// bodies and does not own the initializer.
		loopBindings := tsLoopLexicalNames(w.kinds, n, w.src)
		if len(loopBindings) > 0 {
			w.pushShadowScope(loopBindings...)
		}
		var iterable *sitter.Node
		if kind == "for_in_statement" {
			iterable = n.ChildByFieldName("right")
			w.walk(iterable)
		}
		bounded := tsLoopBounded(w.kinds, n, w.src)
		repeats := tsLoopRepeats(w.kinds, n)
		if w.metrics != nil {
			w.metrics.loopCount++
			w.metrics.decisions++
			if w.loopDepth+1 > w.metrics.loopDepth {
				w.metrics.loopDepth = w.loopDepth + 1
			}
			if !bounded && w.scalingDepth+1 > w.metrics.scalingLoopDepth {
				w.metrics.scalingLoopDepth = w.scalingDepth + 1
			}
		}
		w.loopDepth++
		if !bounded {
			w.scalingDepth++
		}
		if repeats {
			w.repeatDepth++
		}
		for i := range n.ChildCount() {
			child := n.Child(i)
			if !tsSameNode(child, iterable) {
				w.walk(child)
			}
		}
		w.loopDepth--
		if !bounded {
			w.scalingDepth--
		}
		if repeats {
			w.repeatDepth--
		}
		if len(loopBindings) > 0 {
			w.popShadowScope()
		}
		return
	}

	if kind == "jsx_opening_element" || kind == "jsx_self_closing_element" {
		if nameNode := n.ChildByFieldName("name"); nameNode != nil {
			if target, targetFile := resolveJSXCall(w.kinds, nameNode, w.src, w.dir, w.importMap, w.importFiles, w.localNames, w.relFile, w.shadowed, w.ctx, w.lookupImport); target != "" {
				key := target + "\x00" + targetFile
				if !w.seen[key] {
					w.seen[key] = true
					w.rels = append(w.rels, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: targetFile})
				}
				w.recordCall(target)
			}
		}
	}

	if kind == "call_expression" {
		// Seed the performs_io closure: flag the enclosing body when it directly
		// invokes a network/file I/O primitive. Independent of loop depth — a wrapper
		// calls its I/O sink once, and the transitive pass carries the signal upward.
		if w.metrics != nil && !w.metrics.ioDirect && tsIsIOCall(w.kinds, n, w.src, w.ioBindings) {
			w.metrics.ioDirect = true
		}
		if target, targetFile := w.resolveCall(n); target != "" {
			key := target + "\x00" + targetFile
			if !w.seen[key] {
				w.seen[key] = true
				w.rels = append(w.rels, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: targetFile})
			}
			w.recordCall(target)
		} else if w.metrics != nil && w.loopDepth > 0 {
			// Method call on an unknown receiver inside a loop (repo.findMany(),
			// prisma.user.create()). No graph edge today, but its name feeds the perf
			// metric so the performance analyzer can flag per-iteration ORM/fetch I/O.
			if recv, prop := tsMemberCall(w.kinds, n, w.src); prop != "" && !tsCheapMethods[prop] {
				tgt := prop
				if recv != "" {
					tgt = recv + "." + prop
				}
				w.recordInLoop(tgt)
			}
		}
		if args := n.ChildByFieldName("arguments"); args != nil {
			for i := range args.ChildCount() {
				a := args.Child(i)
				if kindOf(w.kinds, a) != "identifier" {
					continue
				}
				name := nodeText(a, w.src)
				target, targetFile, ok := w.lookupRequireValue(name)
				if !ok || target == "" {
					continue
				}
				key := target + "\x00" + targetFile
				if !w.seen[key] {
					w.seen[key] = true
					w.rels = append(w.rels, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: targetFile})
				}
				w.recordCall(target)
			}
		}
		// An array-iterator method with a callback (items.map(cb)) is a loop: its
		// callback body runs per element, but the receiver/other args run once.
		if w.metrics != nil {
			if cb := tsIteratorCallback(w.kinds, n, w.src); cb != nil {
				// A `[a,b,c].map(cb)` over a literal receiver iterates a fixed count — it
				// raises loop_depth but not the scaling depth. The actual w.loopDepth /
				// w.scalingDepth bump happens at the callback body inside walkCallbackSubtree;
				// here we only record the maxes.
				bounded := tsIteratorReceiverBounded(w.kinds, n, w.src)
				w.metrics.loopCount++
				w.metrics.decisions++
				if w.loopDepth+1 > w.metrics.loopDepth {
					w.metrics.loopDepth = w.loopDepth + 1
				}
				if !bounded && w.scalingDepth+1 > w.metrics.scalingLoopDepth {
					w.metrics.scalingLoopDepth = w.scalingDepth + 1
				}
				for i := range n.ChildCount() {
					if c := n.Child(i); tsByteContains(c, cb) {
						w.walkCallbackSubtree(c, cb, bounded)
					} else {
						w.walk(c)
					}
				}
				return
			}
		}
	}

	// `new WebSocket(...)` / `new XMLHttpRequest()` opens a network/stream resource —
	// tag the enclosing body io_direct (constructors are new_expression, not call_expression).
	if kind == "new_expression" {
		if ctor := n.ChildByFieldName("constructor"); ctor != nil {
			if w.metrics != nil && !w.metrics.ioDirect && tsIOConstructors[nodeText(ctor, w.src)] {
				w.metrics.ioDirect = true
			}
			if target, targetFile := resolveTSConstructor(w.kinds, ctor, w.src, w.dir, w.importMap, w.importFiles, w.localNames, w.relFile, w.shadowed, w.lookupImport); target != "" {
				key := facts.RelInstantiates + "\x00" + target + "\x00" + targetFile
				if !w.seen[key] {
					w.seen[key] = true
					w.rels = append(w.rels, facts.Relation{Kind: facts.RelInstantiates, Target: target, TargetFile: targetFile})
				}
			}
		}
	}

	// A `this.<member>` reference inside a class method marks that member used, even
	// when it is not called: React binds event handlers as prop VALUES
	// (onClick={this.handleClick}), so a handler referenced only in JSX has no call
	// edge and would otherwise be mis-reported dead. className is the exact class
	// symbol name, so the target matches the method fact "<dir>.<Class>.<member>".
	if kind == "member_expression" && w.className != "" {
		if obj := n.ChildByFieldName("object"); obj != nil && kindOf(w.kinds, obj) == "this" {
			if prop := n.ChildByFieldName("property"); prop != nil {
				target := w.dir + "." + w.className + "." + nodeText(prop, w.src)
				key := target + "\x00" + w.relFile
				if !w.seen[key] {
					w.seen[key] = true
					w.rels = append(w.rels, facts.Relation{Kind: facts.RelCalls, Target: target, TargetFile: w.relFile})
				}
			}
		}
	}

	for i := range n.ChildCount() {
		w.walk(n.Child(i))
	}
}

// walkCallbackSubtree descends toward an iterator's callback, bumping the loop depth
// exactly at the callback (its body is per-iteration) while walking everything else
// (the receiver, sibling args) at the current depth. When the iterator's receiver is a
// literal (bounded), the scaling depth is NOT bumped — the callback runs a fixed number
// of times, so it does not add a factor of n to Big-O.
func (w *tsBodyWalker) walkCallbackSubtree(n, cb *sitter.Node, bounded bool) {
	if n == nil {
		return
	}
	if n.StartByte() == cb.StartByte() && n.EndByte() == cb.EndByte() {
		// The iterator invokes this callback per element: walk its BODY at +1.
		// We descend into the callback's children directly rather than walk(cb),
		// because walk() would treat the callback as a function scope and reset
		// the depth — but THIS callback genuinely runs per iteration.
		// An iterator receiver is either a literal (constant) or data-derived (scaling);
		// it is never infinite, so repeating and scaling coincide here.
		w.loopDepth++
		if !bounded {
			w.scalingDepth++
			w.repeatDepth++
		}
		for i := range cb.ChildCount() {
			w.walk(cb.Child(i))
		}
		w.loopDepth--
		if !bounded {
			w.scalingDepth--
			w.repeatDepth--
		}
		return
	}
	for i := range n.ChildCount() {
		if c := n.Child(i); tsByteContains(c, cb) {
			w.walkCallbackSubtree(c, cb, bounded)
		} else {
			w.walk(c)
		}
	}
}

// collectCallsWithMetrics walks a function/method body subtree and returns
// deduplicated RelCalls relations plus per-function complexity metrics,
// used for function/method/arrow facts. selfName/selfShort enable direct-recursion
// detection.
// declaresParameters reports whether a member's own function takes any
// parameter, as `yes` or `no`, and nothing when the member has no function at
// all. A callback that ignores what it is handed is a general smell and the
// specific one a framework convention names: a modifier is given the element it
// is attached to, and one that declares no parameter is being used as a bare
// side-effect trigger rather than as a modifier. The answer is a word rather
// than a count because a rule asks "does it take one", and the property forms
// compare a value rather than order it — a count would need a threshold the
// consequent has no way to write.
//
// Only the member's OWN function is read: the first parameter list under the
// member, not one belonging to a callback nested inside it, which would answer
// about somebody else's signature.
func declaresParameters(kinds *tsutil.KindTable, member *sitter.Node) (string, bool) {
	var params *sitter.Node
	var find func(n *sitter.Node, depth int)
	find = func(n *sitter.Node, depth int) {
		if params != nil || n == nil || depth > 3 {
			return
		}
		for i := range n.ChildCount() {
			c := n.Child(i)
			if c == nil {
				continue
			}
			switch kindOf(kinds, c) {
			case "formal_parameters":
				params = c
				return
			case "arrow_function", "function_expression", "call_expression", "arguments":
				find(c, depth+1)
			}
			if params != nil {
				return
			}
		}
	}
	find(member, 0)
	if params == nil {
		return "", false
	}
	for i := range params.ChildCount() {
		switch kindOf(kinds, params.Child(i)) {
		case "(", ")", ",":
		default:
			return "yes", true
		}
	}
	return "no", true
}

func collectCallsWithMetrics(kinds *tsutil.KindTable, node *sitter.Node, src []byte, dir, className string, ctx *extractCtx, selfName, selfShort string) ([]facts.Relation, *tsBodyMetrics) {
	m := &tsBodyMetrics{}
	w := &tsBodyWalker{
		src: src, kinds: kinds, dir: dir, className: className,
		importMap: ctx.importMap, importFiles: ctx.importFiles, localNames: ctx.localNames,
		relFile: ctx.relFile, ctx: ctx, ioBindings: ctx.ioBindings,
		selfName: selfName, selfShort: selfShort, metrics: m, seen: make(map[string]bool),
	}
	if node != nil && tsIsFunctionLike(kindOf(kinds, node)) {
		w.fnBase = 1
	}
	w.walk(node)
	return w.rels, m
}

// noteFieldWrite records an assignment whose target is rooted at `this`, under
// the outermost property that follows it: `this.args.user.name = x` records
// `args`, and `this.selected = y` records `selected`. The root is what a
// convention speaks about — a component must not write through its arguments,
// a tracked function must not set the state it is derived from — and the exact
// path beyond it varies per call site without changing the answer.
//
// Only `this` is followed. An assignment to a local, a parameter, or another
// object is not a claim about the member's own state, and recording it would
// make the prop a list of everything the body touches rather than of what it
// mutates on itself.
func (m *tsBodyMetrics) noteFieldWrite(kinds *tsutil.KindTable, n *sitter.Node, src []byte) {
	if m == nil || n.ChildCount() == 0 {
		return
	}
	target := n.Child(0)
	if target == nil || kindOf(kinds, target) != "member_expression" {
		return
	}
	root := target
	var field string
	for root != nil && kindOf(kinds, root) == "member_expression" {
		if prop := root.ChildByFieldName("property"); prop != nil {
			field = nodeText(prop, src)
		}
		root = root.ChildByFieldName("object")
	}
	if root == nil || kindOf(kinds, root) != "this" || field == "" {
		return
	}
	if m.writeSeen == nil {
		m.writeSeen = map[string]bool{}
	}
	if m.writeSeen[field] {
		return
	}
	m.writeSeen[field] = true
	m.fieldsWritten = append(m.fieldsWritten, field)
}

// applyTSMetrics writes the complexity props onto a function/method fact's Props.
func applyTSMetrics(props map[string]any, m *tsBodyMetrics) {
	if m == nil {
		return
	}
	props["cyclomatic"] = 1 + m.decisions
	if len(m.fieldsWritten) > 0 {
		sort.Strings(m.fieldsWritten)
		props["fields_written"] = m.fieldsWritten
	}
	if m.loopDepth > 0 {
		props["loop_depth"] = m.loopDepth
		// Emit the scaling depth (bounded loops discounted) alongside — even when 0 — so
		// the consumer distinguishes "all loops bounded" from "signal absent".
		props["scaling_loop_depth"] = m.scalingLoopDepth
	}
	if m.loopCount > 0 {
		props["loop_count"] = m.loopCount
	}
	if len(m.callsInLoop) > 0 {
		props["calls_in_loop"] = m.callsInLoop
		// Emit the N+1 subset alongside — even when EMPTY — so the consumer distinguishes
		// "no call repeats" from "signal absent". An omitted key makes the consumer fall
		// back to the unfiltered calls_in_loop, defeating the discount in exactly the case
		// it exists for (every in-loop call sitting inside a constant loop).
		if m.callsInScalingLoop == nil {
			m.callsInScalingLoop = []string{}
		}
		props["calls_in_scaling_loop"] = m.callsInScalingLoop
	}
	if m.recursive {
		props["recursive_self"] = true
	}
	if m.ioDirect {
		props["io_direct"] = true
	}
}

// tsLoopBounded reports whether a syntactic loop's trip count is independent of the input
// size, so it adds no factor of n: a for..of / for..in over an array/object literal, or an
// infinite while(true) / do..while(true) event/retry loop. A C-style for(;;) is treated as
// unbounded (its bound is not statically evident).
//
// It does NOT mean the loop runs a constant number of times — see tsLoopRepeats.
func tsLoopBounded(kinds *tsutil.KindTable, n *sitter.Node, src []byte) bool {
	return tsLoopConstant(kinds, n) || tsLoopInfinite(kinds, n, src)
}

// tsLoopRepeats reports whether the loop body runs a non-constant number of times, so a
// call inside it is an N+1 candidate. Only a genuinely constant loop is excluded: a
// `while (true) { row = await fetch(id) }` reconnect/retry loop queries once per
// iteration even though its depth is discounted. Scaling and repeating differ.
func tsLoopRepeats(kinds *tsutil.KindTable, n *sitter.Node) bool {
	return !tsLoopConstant(kinds, n)
}

// tsSameNode compares stable Tree-sitter node identity across Go wrappers.
func tsSameNode(a, b *sitter.Node) bool {
	// Child and ChildByFieldName each allocate a Go wrapper. Compare the stable
	// underlying Tree-sitter node IDs so a previously walked field child is skipped.
	return a != nil && b != nil && a.Id() == b.Id()
}

// tsLoopLexicalNames returns only let/const bindings introduced by a loop
// header. They shadow outer imports for the lifetime of that loop, including
// destructured names, but are deliberately not added to the containing block.
func tsLoopLexicalNames(kinds *tsutil.KindTable, n *sitter.Node, src []byte) []string {
	if n == nil {
		return nil
	}
	switch kindOf(kinds, n) {
	case "for_in_statement":
		// The grammar exposes `left` as the binding pattern and stores let/const
		// separately in the `kind` field. An assignment-form `for (x of xs)`
		// introduces no binding and must not shadow an outer import; it has no
		// `kind` field at all (codata/T-046).
		kindNode := n.ChildByFieldName("kind")
		if kindNode == nil {
			return nil
		}
		declKind := nodeText(kindNode, src)
		if declKind != "let" && declKind != "const" {
			return nil
		}
		return tsPatternBindingNames(kinds, n.ChildByFieldName("left"), src)
	case "for_statement":
		init := n.ChildByFieldName("initializer")
		if init == nil || kindOf(kinds, init) != "lexical_declaration" {
			return nil
		}
		return tsDeclLexicalNames(kinds, init, src)
	default:
		return nil
	}
}

// tsLoopConstant reports whether a for..of / for..in iterates an array/object literal —
// a compile-time-fixed element count. A while/do loop never qualifies.
func tsLoopConstant(kinds *tsutil.KindTable, n *sitter.Node) bool {
	if kindOf(kinds, n) != "for_in_statement" {
		return false
	}
	r := n.ChildByFieldName("right")
	return r != nil && tsIterableLiteral(kinds, r)
}

// tsLoopInfinite reports whether a loop is the `while (true)` / `do … while (true)` form,
// exited by break/return rather than by exhausting the input.
func tsLoopInfinite(kinds *tsutil.KindTable, n *sitter.Node, src []byte) bool {
	switch kindOf(kinds, n) {
	case "while_statement", "do_statement":
		if c := n.ChildByFieldName("condition"); c != nil {
			return tsIsTrueCondition(kinds, c, src)
		}
	}
	return false
}

// tsIteratorReceiverBounded reports whether an array-iterator call (`recv.map(cb)`) has a
// literal receiver (`[a,b,c].map(...)`), so the callback runs a fixed number of times.
func tsIteratorReceiverBounded(kinds *tsutil.KindTable, n *sitter.Node, src []byte) bool {
	fn := n.ChildByFieldName("function")
	if fn == nil || kindOf(kinds, fn) != "member_expression" {
		return false
	}
	obj := fn.ChildByFieldName("object")
	return obj != nil && tsIterableLiteral(kinds, obj)
}

// tsIterableLiteral reports whether a node is an array/object literal (a fixed-size iterable).
func tsIterableLiteral(kinds *tsutil.KindTable, n *sitter.Node) bool {
	switch kindOf(kinds, n) {
	case "array", "object":
		return true
	}
	return false
}

// tsIsTrueCondition reports whether a loop condition is the constant `true` / a nonzero
// literal — the `while (true) { … }` reconnect/event loop whose iteration count is driven
// by external events, not input size.
func tsIsTrueCondition(kinds *tsutil.KindTable, c *sitter.Node, src []byte) bool {
	inner := c
	if kindOf(kinds, inner) == "parenthesized_expression" && inner.NamedChildCount() > 0 {
		inner = inner.NamedChild(0)
	}
	switch kindOf(kinds, inner) {
	case "true":
		return true
	case "number":
		return nodeText(inner, src) != "0"
	}
	return false
}

// applyDirectIOContract is the streaming/local-fact IO rule: a symbol performs I/O
// only when this file's body (or annotation) established io_direct. Callers are
// not tagged. performs_io is retained as a synonym of io_direct so existing
// readers of the property still see direct I/O, without transitive materialization.
func applyDirectIOContract(allFacts []facts.Fact) {
	for i := range allFacts {
		f := &allFacts[i]
		if f.Kind != facts.KindSymbol {
			continue
		}
		direct, _ := f.Props["io_direct"].(bool)
		if !direct {
			if f.Props != nil {
				delete(f.Props, "performs_io")
			}
			continue
		}
		if f.Props == nil {
			f.Props = map[string]any{}
		}
		f.Props["performs_io"] = true
	}
}

// resolveTSCall resolves a single call_expression to a canonical target fact name,
// or "" when the call cannot be resolved (e.g. a method call on a value of unknown
// type). It resolves:
//   - bare calls `foo()` → imported symbol via importMap, else same-module "<dir>.foo"
//   - `this.method()` inside a class → "<dir>.<className>.method"
func resolveTSCall(kinds *tsutil.KindTable, call *sitter.Node, src []byte, dir, className string, importMap, importFiles map[string]string, localNames map[string]bool, relFile string, shadowed func(string) bool, ctx *extractCtx, lookup func(string) (string, string, bool)) (string, string) {
	fn := call.ChildByFieldName("function")
	if fn == nil {
		return "", ""
	}
	switch kindOf(kinds, fn) {
	case "identifier":
		name := nodeText(fn, src)
		if lookup != nil {
			if target, file, ok := lookup(name); ok {
				return target, file
			}
		}
		if shadowed != nil && shadowed(name) {
			return "", ""
		}
		if lookup == nil {
			if target, ok := importMap[name]; ok {
				return target, importFiles[name]
			}
		}
		if localNames[name] {
			return dir + "." + name, relFile
		}
		if ctx != nil && ctx.externalNames[name] {
			return "", ""
		}
		if ctx != nil && ctx.virtualNames[name] {
			return dir + "." + name, ""
		}
		if ctx != nil && ctx.scriptMode {
			return dir + "." + name, ""
		}
		// Keep an unresolved call attached to its own file for metrics and future
		// local declaration matching. The exact TargetFile prevents a sibling module
		// with the same short name from satisfying this reference.
		return dir + "." + name, relFile
	case "member_expression":
		object := fn.ChildByFieldName("object")
		property := fn.ChildByFieldName("property")
		if object == nil || property == nil {
			return "", ""
		}
		// `this.method()` resolves within the enclosing class; other receivers
		// have an unknown type and are left unresolved to avoid dangling edges.
		if kindOf(kinds, object) == "this" && className != "" {
			return dir + "." + className + "." + nodeText(property, src), relFile
		}
		if kindOf(kinds, object) == "identifier" && kindOf(kinds, property) == "property_identifier" {
			recv := nodeText(object, src)
			if shadowed != nil && shadowed(recv) {
				return "", ""
			}
			if ctx != nil {
				if nsDir, ok := ctx.nsDirs[recv]; ok {
					exportName := nodeText(property, src)
					return bindNamespaceExport(nsDir, ctx.nsIndex[recv], exportName, ctx, func(f string) {
						if ctx.sideReads == nil {
							return
						}
						f = filepath.ToSlash(f)
						if f != "" && f != filepath.ToSlash(ctx.relFile) {
							ctx.sideReads[f] = true
						}
					})
				}
			}
		}
	}
	return "", ""
}

func resolveTSConstructor(kinds *tsutil.KindTable, ctor *sitter.Node, src []byte, dir string, importMap, importFiles map[string]string, localNames map[string]bool, relFile string, shadowed func(string) bool, lookup func(string) (string, string, bool)) (string, string) {
	if ctor == nil || kindOf(kinds, ctor) != "identifier" {
		return "", ""
	}
	name := nodeText(ctor, src)
	if lookup != nil {
		if target, file, ok := lookup(name); ok {
			return target, file
		}
	}
	if shadowed != nil && shadowed(name) {
		return "", ""
	}
	if lookup == nil {
		if target, ok := importMap[name]; ok {
			return target, importFiles[name]
		}
	}
	if localNames[name] {
		return dir + "." + name, relFile
	}
	return "", ""
}

func collectImportNameClasses(kinds *tsutil.KindTable, root *sitter.Node, src []byte, relFile string, aliases map[string]tsAlias) (external, virtual map[string]bool) {
	external = map[string]bool{}
	virtual = map[string]bool{}
	if root == nil {
		return external, virtual
	}
	fileDir := factpath.Dir(relFile)
	addNames := func(dst map[string]bool, stmt *sitter.Node, specifier string, fromRequire bool) {
		if specifier == "" || dst == nil {
			return
		}
		if !fromRequire && importStatementIsTypeOnly(kinds, stmt, src) {
			return
		}
		if fromRequire {
			nameNode := stmt.ChildByFieldName("name")
			if nameNode == nil {
				return
			}
			if kindOf(kinds, nameNode) == "identifier" {
				if n := nodeText(nameNode, src); n != "" {
					dst[n] = true
				}
				return
			}
			if kindOf(kinds, nameNode) == "object_pattern" {
				for _, b := range objectPatternImportBindings(kinds, nameNode, src) {
					if b.local != "" {
						dst[b.local] = true
					}
				}
			}
			return
		}
		clause := findChildByKind(kinds, stmt, "import_clause")
		if clause == nil {
			return
		}
		if nsimp := findChildByKind(kinds, clause, "namespace_import"); nsimp != nil {
			if id := findChildByKind(kinds, nsimp, "identifier"); id != nil {
				if n := nodeText(id, src); n != "" {
					dst[n] = true
				}
			}
		}
		for j := range clause.ChildCount() {
			c := clause.Child(j)
			if kindOf(kinds, c) == "identifier" {
				if n := nodeText(c, src); n != "" {
					dst[n] = true
				}
			}
		}
		named := findChildByKind(kinds, clause, "named_imports")
		if named == nil {
			return
		}
		for j := range named.ChildCount() {
			spec := named.Child(j)
			if kindOf(kinds, spec) != "import_specifier" {
				continue
			}
			if importSpecifierIsTypeOnly(kinds, spec, src) {
				continue
			}
			nameNode := spec.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			local := nodeText(nameNode, src)
			if a := spec.ChildByFieldName("alias"); a != nil {
				local = nodeText(a, src)
			}
			if local != "" {
				dst[local] = true
			}
		}
	}
	classOf := func(specifier string) map[string]bool {
		if isNuxtAppSpecifier(specifier) {
			return virtual
		}
		if _, ext := resolveImportPath(specifier, fileDir, aliases); ext {
			return external
		}
		return nil
	}
	for i := range root.ChildCount() {
		child := root.Child(i)
		switch kindOf(kinds, child) {
		case "import_statement":
			source := findChildByKind(kinds, child, "string")
			if source == nil {
				continue
			}
			spec := strings.Trim(nodeText(source, src), `"'`)
			addNames(classOf(spec), child, spec, false)
		case "lexical_declaration", "variable_declaration":
			for j := range child.ChildCount() {
				d := child.Child(j)
				if kindOf(kinds, d) != "variable_declarator" {
					continue
				}
				spec, ok := literalRequireSpecifier(kinds, d.ChildByFieldName("value"), src)
				if !ok {
					continue
				}
				addNames(classOf(spec), d, spec, true)
			}
		}
	}
	return external, virtual
}

// tsGrammarKey and tsGrammarLanguage name the grammar a tree was parsed with, so a
// cached query is never reused across the two. TypeScript and TSX are separate
// grammars with separate symbol ids, and a query compiled for one cannot be run
// against a tree parsed by the other.
func tsGrammarKey(isTSX bool) string {
	if isTSX {
		return "tsx"
	}
	return "typescript"
}

func tsGrammarLanguage(isTSX bool) *sitter.Language {
	if isTSX {
		return sitter.NewLanguage(typescript.LanguageTSX())
	}
	return sitter.NewLanguage(typescript.LanguageTypescript())
}

// NewGraph binds an immutable graph input snapshot; New retains legacy behavior.
func NewGraph(scope *inputscope.Scope) *TSExtractor { return &TSExtractor{inputScope: scope} }

// aliasesAtDirFromListing skips only names absent from a completed listing.
// A failed listing retains the old read path: individual configs may remain
// readable even when their parent cannot be enumerated. Captured bytes win over
// live absence, and any present entry (including a symlink) uses the real reader.
func aliasesAtDirFromListing(ctx context.Context, dir string, entries []fs.DirEntry, listingErr error, scope *inputscope.Scope) (map[string]tsAlias, bool) {
	if listingErr != nil {
		return aliasesAtDir(ctx, dir, scope)
	}
	present := [len(tsAliasConfigNames)]bool{}
	for _, entry := range entries {
		for i, name := range tsAliasConfigNames {
			// A differently cased name can satisfy the real reader on a
			// case-insensitive filesystem. Defer folded matches to that reader.
			if strings.EqualFold(entry.Name(), name) {
				present[i] = true
			}
		}
	}
	var ov *fileOverlay
	if ctx != nil {
		ov, _ = ctx.Value(overlayKey{}).(*fileOverlay)
	}
	probe := probeFrom(ctx)
	for i, name := range tsAliasConfigNames {
		path := filepath.Join(dir, name)
		var captured bool
		if ov != nil {
			_, captured = ov.byAbs[absOverlayKey(path)]
		}
		if !present[i] && !captured {
			// Keep the prior absence ledger so retained discovery semantics and its
			// existing observation oracles are unchanged by this first optimization.
			if probe != nil && scope.Allowed(path, false) {
				probe.record(absOverlayKey(path), observedMissing)
			}
			continue
		}
		if aliases, ok := tryParseTSConfigAliases(ctx, path, scope); ok {
			return aliases, true
		}
	}
	return nil, false
}
