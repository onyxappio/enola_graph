# facts.jsonl

One JSON fact per line. Facts and their relations are sorted before
serialization.

## Fact object

| Field | Type | Present when | Meaning |
|---|---|---|---|
| `kind` | string | always | Fact kind — [Fact kinds](#fact-kinds) |
| `name` | string | always | Canonical name. For path-shaped kinds (`module`, `test_ref`, `file_ref`), this is a repo-relative path |
| `file` | string | when set | Source file, relative to the repo root; prefixed `<repo>/` in multi-repo mode |
| `line` | int | when measured | 1-based start line |
| `end_line` | int | when measured | 1-based, inclusive end line of the span; see [TypeScript and JavaScript end lines](#typescript-and-javascript-end-lines) |
| `column` | int | when measured | 1-based start column |
| `end_column` | int | when measured | 1-based column one past the span's end |
| `repo` | string | always | Repository label: the repository's own name taken from its git remote, or its directory name when there is no usable remote. A single-repo snapshot carries it too, with the same value on every fact — a snapshot is multi-repo when more than one distinct value appears, not when the field is present |
| `props` | object | when set | Kind-specific properties — per-kind sections below |
| `relations` | array of Relation | when set | Directed edges to other facts |
| `id` | string, 32 lowercase hex chars | current writers: always; historical version-1 writers: when supported | Fact identity — [Identity and IDs](#identity-and-ids) |

## TypeScript and JavaScript end lines

`end_line` is the last line of the declaration itself. **A declaration that
contains a syntax error, or has one after it on its closing line, has no
`end_line`.** The grammar reports errors on some valid TypeScript too, and no
boundary is guessed from error recovery. A class field, and an `export default`
value, include their statement's semicolon even on a later line, and the value
also includes wrapping parentheses or `as`, as TypeScript counts them. Vue and Svelte file-level component
symbols have none either.

Measured on one large TypeScript product (144,727 TS/JS symbols, extractor v330):
69 have no `end_line` (0.05%):

| Form | Symbols |
|---|---|
| generic tagged template, ``sql<T[]>`...` `` | 36 |
| Vue component symbol | 17 |
| `import('x').T` type | 10 |
| `for` condition `i < unique.length` | 4 |
| JSX text the grammar rejects | 2 |

## Relation object

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | Relation kind — [Relation kinds](#relation-kinds) |
| `target` | string | The target fact's **name** |
| `target_kind` | string, when set | The target fact's kind; disambiguates same-named facts during resolution |
| `target_id` | string, 32 lowercase hex chars, when set | Resolved target identity — [Relation target resolution](#relation-target-resolution) |

Use `target_id` when present. When absent, preserve `target` as an unresolved
reference. It may name an external target, be ambiguous, or come from a
historical writer that did not emit IDs.

### Relation target resolution

Current writers resolve `target_id` using the source fact's repository and, when
`target_kind` is present, only consider facts of that kind:

1. Find facts named `target` in the source fact's repository.
2. Emit an ID if all local matches have the same identity.
3. If there is no local match, emit an ID only if all matches across the
   snapshot have the same identity.

Do not choose an arbitrary fact when `target_id` is absent.

## Identity and IDs

Ordinary facts use `sha256(repo \0 kind \0 name \0 file)`, truncated to 128 bits
and written as 32 lowercase hex characters. Generic repository-plugin kinds in
the reserved `plugin:` namespace use `(repo, kind, name)` as identity and omit
the owner file from that identity. Both forms exclude source positions.

For ordinary facts the ID identifies `(repo, kind, name, file)`; for plugin facts
it identifies `(repo, kind, name)`, so moving a plugin entity to a different
owner file does not change its ID. The ID does not uniquely identify a JSONL
record: facts with the same identity share an ID. A consumer materializing one
node per ID must combine relations and define how it retains locations and
conflicting props. Preserve the original JSONL records when raw record fidelity
is required.

Ordinary-fact ID stability requires all four identity inputs to remain stable;
plugin-fact ID stability requires `repo`, `kind`, and `name` to remain stable.
`repo` normally comes from the Git remote's repository name and falls back to
the checkout directory name when no usable remote exists. Remote-less checkouts
under different directory names therefore produce different IDs.

### The name rules underneath

Enola's internal graph resolves relation targets by name. `facts.jsonl` is not a
deduplicated node set, so names are not uniqueness guarantees. Ordinary facts
may share `(repo, kind, name)` across different owner files; generic plugin
facts deliberately use that tuple as their stable entity identity while keeping
the owner file separate.

Use `id` to preserve each writer's identity contract. Retain `repo`; removing it
merges identities across repositories.

Name normalization: for path-shaped kinds (`module`, `test_ref`, `file_ref`)
the store normalizes `name` to forward slashes. No other kind's name is
normalized — PHP symbol names use backslashes as namespace separators
(`App\Http\Controllers\UserController`), and rewriting them would break
resolution. `Relation.Target` is never normalized: it must spell the target
fact's name exactly as that fact carries it.

## Fact kinds

| Kind | Name is | Carries relations | Notes |
|---|---|---|---|
| `module` | repo-relative directory path | yes | A package-level grouping (Go package, TS module dir, ...) |
| `symbol` | canonical symbol name (`pkg.Type`, `Owner#method`) | yes | Functions, methods, types, classes, variables, ... |
| `route` | endpoint path or wire path (`/v1/x`, `/pkg.Svc/M`) | yes | HTTP/gRPC/GraphQL surface, client or server side |
| `storage` | table / bucket / topic name | yes (`declares`) | Databases, object stores, messaging topics |
| `dependency` | `<importer> -> <target>` for an import edge; the package name for a declared external package | yes (`imports`) | Import edges and declared packages |
| `service` | repository label | yes (`depends_on`) | A whole repo — multi-repo (append) mode only |
| `intent` | the declared entry's name | yes | Architecture declared in `enola-intent.yaml`, not measured from source |
| `extraction` | `<extractor>:<account>` (e.g. `ruby:calls`) | no | An extractor's own coverage account for one repo |
| `association` | `Model#macro` (e.g. `Order#items`) or `Child<Parent` for an STI chain | no | A framework model relationship (Rails belongs_to/has_many, ...) |
| `test_ref` | test file path | yes (`calls`, `instantiates`) | Reference-only: which production symbols a test exercises. Test files are otherwise excluded from indexing |
| `file_ref` | source file path | yes (`calls`, `instantiates`) | Reference-only: call edges made in file-scope (top-level) code with no enclosing symbol |
| `lint` | the linter finding's id | no | A finding an external linter reported through the provider seam |
| `fsm_machine` | configured machine id | yes | A repository-configured rule table or reducer/interpreter with resolved declaration evidence |
| `fsm_state` | `<machine>/state:<path>` | yes | A declared state; nested regions use dotted paths and explicit `fsm_parent` links |
| `fsm_event` | `<machine>/event:<tag>` | yes | An event type or literal declared by the configured machine |
| `fsm_transition` | `<machine>/transition:<structural-key>` | yes | One decision branch or declared rule, with source state, target, triggers, guards and direct actions |
| `fsm_command` | `<machine>/command:<tag>` | yes | A declared command/effect; outcomes and proven code handlers are separate relations |

#### Finite-state-machine facts

FSM extraction is opt-in through repository-local `state_machines:` configuration;
Effect usage and familiar type or string names do not admit a machine. The two
adapters share the five fact kinds above. They preserve only locally established
facts and direct links. A source fact's `file`, `line` and `end_line` identify the
source declaration or code site; a machine's cross-file type declarations are read
dependencies of the configured machine contribution.

Canonical names are stable under source movement and trivia edits:

- `fsm_machine`: the configured `id`.
- `fsm_state`: `<id>/state:<state-path>`; parent regions are explicit nodes.
- `fsm_event`: `<id>/event:<event-tag>`.
- `fsm_transition`: `<id>/transition:<structural-key>`.
- `fsm_command`: `<id>/command:<command-tag>`.

`fsm_machine` carries `adapter` (`rule_table` or `reducer_interpreter`) and
`admission_status`. Its `fsm_typed_by` relations identify configured source types;
`fsm_initial` points to the declared initial state when it is resolved. A state
carries `state_tag`, `state_path`, optional `parent_state`, and
`declaration_status`; `fsm_parent` names its parent state and `fsm_entry_emits`
names commands directly emitted on entry. An event carries `event_tag` and
`event_role` (for example `machine_event` or `effect_result`). A command carries
`command_tag` and `command_role` (for example `effect_request`).

A transition is one rule-table entry or one return branch in the configured
interpreter call graph. `fsm_from`, `fsm_to` and one or more `fsm_on` relations
describe direct endpoints and triggers. An OR trigger remains one transition
with multiple `fsm_on` edges. `fsm_emits` points to directly emitted commands;
`fsm_guard_ref` / `fsm_guard_calls` and `fsm_reducer_ref` / `fsm_action_calls`
point to guard and action code. `fsm_declared_in` identifies the implementing
registration or handler symbol. Useful evidence props include `rule_id`,
`branch_ordinal`, `selection`, `availability`, `path_conditions`, `guard_text`,
`action_line`, and the `*_status` fields. Unsupported or dynamic expressions
retain unknown statuses and extraction coverage counts.

Code symbols carry interaction evidence on the source fact, not on the relation
wire object. `fsm_constructs_event` records event construction;
`fsm_dispatches` records a separately proven call to the configured machine sink;
`fsm_dispatches_unknown_event` records a proven sink with an unproven event value;
`fsm_handles_command` records a handler proven by the configured typed binding.
Their source facts carry `fsm_evidence_sites` when several sites merge into one
symbol fact. An event constructor alone does not prove dispatch, and an unknown
dispatch never names a guessed event.

`extraction` facts named `typescript:fsm:<machine>...` report adapter coverage,
including detected, modeled and unresolved branches, entry effects, dispatches
and handlers. `partial` or `unknown` means queries cannot treat an absent state,
handler or dispatch as dead code. No transitive attributes or derived
reachability facts are materialized by FSM extraction. See
[repository configuration and adapter limits](../accuracy/fsm-config.md).

### symbol

Contract props:

- `symbol_kind`: one of `function`, `method`, `getter`, `struct`,
  `interface`, `type`, `class`, `variable`, `constant`, `enum`

### module

- `module_role`: `production` | `test` | `tooling` | `unknown`. Absent means
  included in production analyses.
- Compilation-unit props, at most one set: `crate` (Rust), `project` (C#),
  `jvm_module` (Scala), `pub_package` (Dart) — the build unit a module compiles
  into. Several modules may share one value; that is what makes a cycle between
  them legal or not.

### route

- `source`: which pass or contract format produced the route —
  [Route sources](#route-sources). Absent on routes from framework passes that
  register no provenance (most server-side route declarations carry none), so a
  consumer must treat it as optional rather than as the route's classifier.
- `role`: `client` | `server`. Absent means server: a route declaration found
  without a call site is a served endpoint.
- `type`: sub-classifies beyond HTTP — `grpc` | `graphql` | `middleware`.
  Absent means a plain HTTP route. A gRPC route's path is the wire path
  `/pkg.Service/Method`.
- `framework`: mostly descriptive; the value `grpc` is branched on (it labels
  cross-repo edges via=grpc).
- `method`: the HTTP verb; `*` means the route handles every verb (a raw
  servlet, or a mapping declared without one).

### dependency

- `source`: where the import resolves — `internal` | `external` | `stdlib` | `framework` (a compiler/framework-provided virtual module).
  This is a second, unrelated vocabulary on the same prop key as route's
  `source`, discriminated by the fact's kind. Reading `source` without first
  checking kind gets a value from the wrong vocabulary.
- `type`: `package` marks a declared external package read from a manifest
  rather than an import edge between this repository's own modules. In
  multi-repo mode two further values name cross-repo facts: `cross_repo` is a
  real directional edge (one repo imports or calls the other) and is the only
  one carrying a `depends_on` relation. `cross_repo_shared_code` is a
  symmetric coupling: two repos declaring the same distinctive type names,
  with no relation attached, because shared code is not a dependency and does
  not compose across hops.
- `ecosystem`: the packaging system a declared package was declared in — `go` |
  `npm` | `rubygems` | `cargo` | `pub` | `pypi`.
- `target_file`: repo-relative file the producer reports the target to be
  defined in; disambiguates a name several files declare. Absent, the target
  resolves by name alone.
- `via`: how a cross-repo edge was established — [Via kinds](#via-kinds)
  (multi-repo mode).
- `param_segment_endpoints`, `param_segment_endpoint_count`: on an HTTP cross-repo
  edge, the endpoints that matched only because a server path parameter stood in for
  a literal client segment (`linking.match_literal_against_params`). Each is also in
  `endpoints`. The edge's `confidence` is the strongest among its endpoints, so this
  list is how to weigh the looser ones.
- `coupling_kind`: on a synthetic module-coupling edge derived from
  references rather than read from an import statement), which reference
  produced it — `reference` (constant-receiver call), `inheritance`, `mixin`,
  `association` (ActiveRecord has_many/belongs_to, which is bidirectional by
  nature and must not be read as a cycle), `require`, `packwerk`, or
  `symbol-rollup` (rolled up from resolved symbol edges, for languages with no
  import statement). Absent means unclassified — a normal edge. Where several
  references produce one edge the hardest kind wins.

### storage

- `storage_kind`: e.g. `topic` — a messaging topic reference, as opposed to a
  database table or object store. The topic name is the fact's `name`.
- `messaging_role`: `producer` | `consumer`. Absent when only a bare topic
  reference was seen; the direction is then inferred from the topic name's
  owning-service prefix.
- `messaging_operation`: `publish` | `subscribe`.
- `source` on a topic fact: a third vocabulary on the `source` key, again
  discriminated by kind — `asyncapi` (read from an AsyncAPI spec),
  `go-kafka-call` or `typescript-kafka-call` (a call site).
- `messaging`: the protocol carried by the topic operation (e.g. `kafka`).
  Security suffixes describe the transport, not a different broker, so
  `kafka-secure` is read as the same family as `kafka`.

Contract-bound topic operations additionally carry `messaging_*` binding props
written by the contract binder. Two of them have a fixed vocabulary:
`messaging_contract_status` is `bound`, `undeclared`, `ambiguous` or
`protocol_mismatch`, and `messaging_implementation_status` is `implemented` or
`unimplemented` — a missing binding is explainable rather than a bare absence.
The remaining `messaging_*` props (`messaging_contract_bound`,
`messaging_contract_file`, ...) carry ids, counts and file paths.

### service (multi-repo mode)

- `edge_coverage`: array of `{edge_type, detected, resolved, unresolved}` —
  how many outbound call sites of each type were detected and resolved to a
  loaded service.

### intent

- `intent_kind`: the declared entry's kind — e.g. `service`, `seam` /
  `consumes`, `layer`, `claim`, plus knowledge-page kinds (`page`, `relation`,
  `anchor`). Kind-specific props follow the declaration (a layer carries
  `layer_name`, `order`, `paths`).
- `source`: the declaration file (e.g. `enola-intent.yaml`).
- `overridden`: set when a cluster config replaced the repo's own declaration.

### extraction

- `extractor`, `language`
- `edge_coverage`: same shape as on service facts — the extractor's own account
  of detected vs resolved edges.
- `unresolved_*`: per-cause counts the extractor could not resolve (e.g.
  `unresolved_macros`).
- A declared in-house client's account, one per repository and named
  `<extractor>:client:<name>`, carries `client_spec`, `receivers` (class members declared
  with one of its receiver types), `edge_coverage` with edge type `configured_http_call`
  (detected: calls through the client, resolved: routes they became, unresolved:
  skipped) and `skipped`, per-cause counts written `cause=n,...` (`dynamic_path`,
  `missing_path_argument`, `non_route_path`). It is emitted even when the client found
  nothing, so a declaration that matches nothing is visible.

### association

- `model`, `macro` (e.g. `has_many`), `target`; `through` when set.
- STI chains are emitted as associations with `macro: inherits`.

### lint

- `lint_engine`, `lint_rule`, `lint_severity`, `line`, `message`

### test_ref / file_ref

Reference-only kinds. They carry only reference edges — `calls`, and
`instantiates` where the reference is a constructor call — naming the
production symbols they exercise; nothing counts them as coupling. A consumer
that builds a call graph should treat their targets as "referenced" without
adding them to coupling metrics.

## Relation kinds

TypeScript and JavaScript reference links start at the innermost declaration
(function, class, type, constant, member) that names the target. The file
reference fact is their source only for module-level code, so a file does not
link a target that only its declarations use. A member is linked only when its
name is written and its owner is known from the source (`ns.x`, `this.x`,
`Class.x`); members of inferred types are not guessed. Consumers asking whether
a symbol is used must accept `calls`, `uses_type` and `uses_value`. The two
`uses_*` kinds do not count toward coupling fan-in or fan-out.

| Kind | Meaning |
|---|---|
| `declares` | Source is declared in target. A symbol, route, or storage fact points to its containing `module`; no inverse module-to-child relation is emitted |
| `imports` | Source imports/depends on target (module or package) |
| `calls` | Source calls target (a call, `new`, or a JSX render) |
| `uses_type` | Source names target in a type position: an annotation, a generic argument, `extends` of an interface, `implements`-like forms, `typeof`, `import('x').T`. A reference, not a call |
| `uses_value` | Source reads or passes target as a value without calling it: a constant, a function handed over, a shorthand property, a base class, a member written by name. A reference, not a call |
| `implements` | Source implements/extends target (an interface, a base class) |
| `depends_on` | Source depends on target — used for cross-repo service edges (multi-repo mode) |
| `instantiates` | Source constructs an instance of target via a constructor call |
| `injects` | Source declares target as a DI-injected constructor parameter |
| `has_method` | Owner type (struct/interface/class) declares target as a method. Synthesized, not read from source |
| `handled_by` | A route/endpoint is served by target (e.g. a gRPC RPC route to its handler method). Added post-extraction |
| `implemented_by` | A declared contract operation is implemented by a code symbol. Added post-extraction |
| `names` | Source names target by symbol literal without calling it — a method name passed as data for something else to dispatch. A reference, not a call |
| `fsm_parent` | A nested state is contained by its parent state |
| `fsm_initial` | A machine's initial state |
| `fsm_from` | A transition's source state |
| `fsm_to` | A transition's destination state |
| `fsm_on` | An event that triggers a transition |
| `fsm_emits` | A transition directly emits a command |
| `fsm_entry_emits` | Entering a state directly emits a command |
| `fsm_outcome` | A command may settle with the linked event outcome |
| `fsm_guard_ref` | A transition names a guard declaration |
| `fsm_reducer_ref` | A transition names a reducer/action declaration |
| `fsm_guard_calls` | A transition guard directly calls code |
| `fsm_action_calls` | A transition action directly calls code |
| `fsm_declared_in` | A transition is declared by a registration or handler symbol |
| `fsm_typed_by` | A machine is bound to a source type |
| `fsm_constructs_event` | Code constructs an event value |
| `fsm_dispatches` | Code dispatches a resolved event to the configured machine |
| `fsm_dispatches_unknown_event` | Code reaches the configured sink, but its event cannot be resolved |
| `fsm_handles_command` | Code is a type-bound handler for a command |

## Route sources

The `source` prop on a route fact: which extractor pass or contract format
produced it.

HTTP client call sites:

| Value | Meaning |
|---|---|
| `go-http-client` | Go net/http call site |
| `ts-http-client` | TypeScript fetch/axios call site |
| `ruby-http-client` | Ruby HTTP call site |
| `php-http-client` | PHP HTTP call site |
| `java-http-client` | Spring RestTemplate / WebClient |
| `feign` | Spring Cloud @FeignClient interface |
| `retrofit` | Kotlin/Java Retrofit service interface |
| `urlsession` | Swift URLSession |
| `swift-endpoint` | Swift endpoint enum / protocol extension |
| `scala-http-client` | sttp / Play WS / http4s client |
| `dart-http-client` | Dart package:http / dio / chopper call site or annotated interface |
| `configured-http-client` | call site through an in-house client declared under `clients:` in the config; carries `client_spec` (the declaring spec's name) and, when the call names a service, `target_hint` |

gRPC client call sites: `go-grpc-client`, `ts-grpc-client`,
`python-grpc-client`.

Contract-derived routes (read from a spec or IDL — an interface, not a call
site): `grpc-proto` (.proto service definition), `openapi`,
`openapi-typescript` (generated TS client from a spec).

GraphQL: `graphql-ruby-dsl` (server field DSL), `graphql-sdl` (schema-first
server SDL), `graphql-code-first-decorator` (NestJS GraphQL or TypeGraphQL root
decorator), `graphql-nexus` and `graphql-pothos` (code-first builder APIs),
`graphql-tag` (client operations in tagged templates), `graphql-client-call`
(static document passed through a GraphQL client or HTTP request),
`graphql-operation-file` (standalone .graphql documents), and
`graphql-ruby-string` (Ruby operation-string literals).

Framework route declarations: `symfony-config` (Symfony YAML/XML),
`play-routes` (Play conf/routes), `pekko-http`, `http4s`, `angular-router`.

## Via kinds

The `via` prop on a cross-repo dependency fact (multi-repo mode): how the
edge was established.

| Value | Meaning |
|---|---|
| `http` | OpenAPI/spec-derived client call |
| `http-client` | hand-written HTTP client call site |
| `grpc` | gRPC call site or service stub |
| `graphql` | GraphQL operation matched to a root field |
| `kafka` | topic produced by one repo, consumed by another |
| `import` | shared-library import |
| `shared_symbols` | two repos declaring the same exported symbols — evidence of shared code, not a call |
| `object-storage` | one repo writes objects to a bucket path another reads (declared seams; no linker measures it yet) |

## Descriptive props

Props outside the contract — `language`, `exported`, `handler`, `superclass`,
line counts, complexity metrics — are metadata. Extractors can add or remove
them without changing `format_version`; consumers must not require them. The
contract props are the ones documented above.
