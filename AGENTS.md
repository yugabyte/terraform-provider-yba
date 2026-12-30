<!--
Licensed to YugabyteDB, Inc. under one or more contributor license
agreements. See the NOTICE file distributed with this work for
additional information regarding copyright ownership. Yugabyte
licenses this file to you under the Mozilla License, Version 2.0
(the "License"); you may not use this file except in compliance
with the License.  You may obtain a copy of the License at
http://mozilla.org/MPL/2.0/.
-->

# Agents

Instructions for AI coding assistants working on `terraform-provider-yba`.

This is the **publicly released** YBA Terraform provider (v1.0). Schemas, field
names, and lifecycle behaviour are API contracts that ship into customer
state files. Bias toward the safer, more thoroughly tested, more clearly
documented option.

This file is for the implementing agent: what a change needs to be correct.
`REVIEW.md` is for the reviewing agent: how a change fits the codebase and
holds up over time.

## Change scope

Limit edits to the files and symbols needed for the requested behaviour or
API contract. **Do not** sweep large parts of the codebase unrelated to
that work with changes that only adjust lint, formatting, style,
comments (including doc-only rewording), license headers, or similar
incidental churn. Keep reviews focused; run formatters on files you
actually touch unless the operator explicitly asked for a repo-wide
cleanup.

A bug in the same class as the one you fix (the same cause in a sibling
field, block, or resource) is in scope: fix it in the same change, with
one rule that removes the class rather than a patch for each instance.

Change code for a review comment, from a teammate or a review bot, only
when the comment shows a correctness or functionality bug. Otherwise
reply on the thread with the evidence (the YBA source, the Terraform
refresh flow) and leave the code as it is.

That rule is for comments after the PR opens. Before it opens, review the
change against `REVIEW.md` yourself and add what `REVIEW.md` or this file
asks for (a `Test<X>Guardrails` test, a test for the rule that a code comment
claims). Leave out a test only when it would catch nothing; do not leave a
required test for the reviewer to ask for and then decline it.

## License

Use the **MPL-2.0** boilerplate at the top of every Go, shell, and Markdown
file. Copy it verbatim from any existing `internal/` source file.

## Build & Test

The build system is `GNUmakefile`. Key targets:

| Target | Use |
| --- | --- |
| `make install` | Build + install to `~/.terraform.d/plugins/...` and write a `dev_overrides` `.terraformrc`. |
| `make test` | Unit tests via `gotestsum` (`./... -skip '^TestAcc'`) — no YBA, no creds, fast. |
| `make acctest` | Acceptance tests (`TF_ACC=1`, live YBA + cloud creds, slow). Use `make acctest-long` for the universe tests; CI runs that tier on pushes to `main`. |
| `make documents` (`make docs`) | Regenerate `docs/` from `templates/` + schema via `tfplugindocs`. **Run after every schema change** and commit the diff. |
| `make fmt` | Format / auto-fix Go (`golines`, 100-col); alias of `lint-fix`. |
| `make fmtTf` | `terraform fmt -recursive`. |
| `make lint` | `golangci-lint` (`lint-go`) + docs lint (`lint-docs`). |

Before declaring any change done: `go vet ./... && make lint && make test &&
make install`. For schema changes, also `make documents`.

**critical: never commit or push code that fails `make lint`.** CI runs
`golangci-lint run ./...` on every PR and a lint failure blocks the merge — it
is trivial to catch locally first, so always run `make lint` (or at minimum
`golangci-lint run ./...`) before committing. This applies to **every** Go file
the change touches, including pre-existing lint issues in files you edit:
`golines` (100-col) and `staticcheck` are the usual offenders. Auto-fix
formatting only in the files the change touches, with `golangci-lint fmt
<files>`; `golangci-lint fmt ./...` also rewrites files the change does not
touch (see Change scope). For an unavoidable deprecated-API use, add a
narrowly-scoped `//nolint:<linter> // <reason>` rather than leaving the build
red.

## Comments

- **critical: the default for a comment is to delete it.** Keep one only when
  a competent reader would do the wrong thing without it (an API quirk, a
  race, the reason for a magic number), in one or two lines.
- **critical: never write a measurement in a comment or doc**, such as how
  long a test or a CI run takes. It goes stale, and nothing fails when it does.

## Resource Design (non-negotiable)

- `ForceNew` whenever the YBA endpoint has no PUT — say so in the field
  `Description`.
- `ExactlyOneOf` on every polymorphic block; back it with a package-level
  slice so the schema, type-resolver switch, and tests stay in sync.
- `Sensitive: true` for every credential. Credentials that persist in
  state also get a `~> **Security Note:**` callout in the resource
  `Description`; `WriteOnly` arguments never reach state, so a plain
  `~> **Note:**` explaining the write-only behaviour is enough.
- `Importer` is required unless YBA truly cannot import.
- `Description` is required on every field, nested block fields
  included, and on the resource itself — these strings render directly
  into user-facing docs.
- Every resource gets a working example at
  `examples/resources/yba_<name>/resource.tf`.
- **critical: every new resource (and data source) also gets a doc
  template at `templates/resources/<name>.md.tmpl`** — copy a sibling's
  shape: front matter, `{{ .Description }}`, an Example Usage section
  with `tffile` pointing at the example, `{{ .SchemaMarkdown }}`, and an
  `## Import` section with the import command. Without a template,
  `make documents` silently falls back to tfplugindocs' default layout
  and the published doc ships with **no Import section**; `make lint`
  does not catch this because the defaulted doc still validates.
- Every new resource and data source also gets a line in the list in
  `templates/index.md`, which is written by hand: `make documents` only
  copies it to `docs/index.md`. `make lint` fails when a line is missing.

## Lifecycle

- `Create` calls `d.SetId` only after the YBA task reaches a terminal
  success state.
- `Read` is idempotent against out-of-band deletes: detect the gone
  resource (see Error & Task Handling for when a 404 counts),
  `d.SetId("")`, return `nil`.
- `Delete` is idempotent for already-gone resources **and surfaces every
  other failure**. `tflog.Warn(...) + return nil` on non-404 errors is
  banned — it silently corrupts state.
- For "in-use" delete failures, decide per resource type: detach
  referencing resources first only when the detach is safe and mechanical;
  when it implies a real operation on the referencing resource (e.g. a
  certificate — repointing universes is a user decision), fail with an
  error that names the referencing resources instead. Either way, do not
  substring-match YBA's error body in the resource layer.
- When YBA returns a value in another form than the configuration (masked,
  re-encoded, split, or merged with other values), reconcile it in code on
  refresh and on import: keep the state value in `Read`, or add a
  `DiffSuppressFunc`. After an import, `Read` has no state to compare, so
  compare at plan time (`CustomizeDiff` or a `DiffSuppressFunc`). Judge the
  two forms equal by the rule that `Update` uses to decide whether to send
  the change, so a plan shows only what an apply changes
  (`keepEquivalentSpecificGFlags` reuses `gflagsChanged`). A doc escape
  (`ignore_changes`) is only for a value that YBA cannot return, such as a
  masked credential.

## Error & Task Handling

- Route every HTTP error through `utils.ErrorFromHTTPResponse`. Do not
  roll your own status helper.
- **critical: a 404 means "gone" only on a route that every supported
  YBA has.** YBA's router answers a route that its build lacks with a
  404 too (`HTTP Client Error: 404(Not Found)`), and
  `utils.IsHTTPNotFound`, `utils.IsResourceGone` and
  `utils.IsUniverseMissing` read every 404 as gone. A wrong "gone" drops
  a live resource from state. On a route newer than the oldest supported
  YBA, or a preview route, clear state only on a non-404 verdict
  (`!utils.IsHTTPNotFound(resp) && utils.IsUniverseMissing(resp, err)`,
  since YBA reports a gone universe as a 400 `Cannot find universe`), or
  confirm through a route that every YBA has (the v1 universe GET, a list)
  first.
- For "missing resource" conditions YBA returns through non-404 shapes
  (400/500 with body markers), prefer typed detection (a sentinel error +
  `errors.Is`) over substring-matching YBA's error body in resource code.
  For a GET of a resource by its UUID, use `utils.IsResourceGone`; a 400
  counts only when it names that UUID, not a parent's. Read an error body
  from `err`, never from `resp.Body`.
- Every universe-mutating call goes through `utils.DispatchAndWait`
  (dispatch + 409 retry + `WaitForTask`) or
  `utils.RetryOnUniverseTaskConflict` (dispatch + 409 retry only).
  Hand-rolling the dispatch-wait-retry triplet is a bug waiting to happen.
- Pre-validating a request against a stable, obvious YBA rule (e.g. a
  rotation trigger on a disabled TLS channel) is preferred when the
  provider error can name the Terraform field; let the server error
  surface for value-level rules that vary by version.
- Gate a resource or block on the YBA build that ships its API with a
  `utils.YBAMinimumVersion{Stable, Preview}`: one minimum per release
  line, each the first build where the API the provider targets is
  public on that line (name the yugabyte-db commit in the comment).
  Check it at plan time in `CustomizeDiff` through the cached
  `meta.AppVersion(ctx)` and `utils.MeetsMinimum`, name the block in
  the error, and let a build the parser cannot read through with a
  `tflog.Warn` — the server stays the backstop. Custom builds without a
  `-bN` compare equal within their release (YBA's own rule) and pass.
  Experimental patch builds ("2.31.0.4263-b4": fourth version part
  >= 1000, the range the release tooling reserves for experimental
  patch branches; YBM's internal YBAs run these) are assumed to meet
  every minimum (`utils.IsExperimentalPatchVersion` short-circuits
  `MeetsMinimum`): their base and cherry-picks are not derivable from
  the version string, and only Yugabyte-run tooling targets them.
  The `Description` states only the stable minimum, as a release
  (`2026.1.2.0`). The preview minimum and every `-bN` build are internal:
  they gate in code and stay out of the docs.
  Reference: `internal/telemetry/version_gate.go`.

## Use `internal/utils` First

Almost every helper you might want already exists in `internal/utils`.
Check before adding: pointer helpers (`GetBoolPointer`, `GetStringPointer`,
`GetInt32Pointer`), list/map plumbing (`MapFromSingletonList`,
`StringSlice`, `StringMap`), HTTP error helpers (`ErrorFromHTTPResponse`,
`IsHTTPNotFound`, `IsResourceGone`, `IsUniverseTaskConflict`), task
helpers (`WaitForTask`, `DispatchAndWait`, `RetryOnUniverseTaskConflict`,
and `RunParallel` for independent per-universe work), and update-time
state revert (`RevertFields`). If something is genuinely missing, add it to
`utils` with tests rather than inlining.

## Generated Client

The provider depends on a single generated SDK: `client` =
`github.com/yugabyte/platform-go-client` (v1), imported under the `client`
alias. There is no v2 client wired in yet — the `make updatev2client`
target scaffolds a future `github.com/yugabyte/platform-go-client/v2`, but
it is not a `go.mod` dependency and is not used in code.

For YBA endpoints not yet in the generated client, add a typed wrapper to
`internal/api` on the `VanillaClient` type (`internal/api/api.go`) — see
`internal/api/release_update.go` / `internal/api/update_options.go` for the
reference shape.

## Tests

Two classes:

- Unit (`Test*`) — fast, hermetic. Drive the real generated client through
  `httptest.NewServer` when you need to exercise HTTP error paths (the
  `*GenericOpenAPIError` types cannot be hand-constructed). Add cheap
  schema sanity tests for polymorphic blocks (`ForceNew`, `MaxItems=1`,
  `ExactlyOneOf`, every block wired through the type switch).
- Acceptance (`TestAcc*`) — required for any new resource and for any
  lifecycle-affecting change. Run with `make acctest`. Leave the long tier
  (`TestAccLong*`) to the operator: open or update the PR and name the
  long tests that cover the change. The standing fixtures are shared, so
  a run you start can collide with one already in progress.

Reproduce a bug before you fix it: run a test that fails on the current
code (an acceptance test against the fixture when the bug depends on YBA
behaviour), then write the fix and run the test again.

Fix a broken acceptance fixture in `acctest/` or on the fixture host.
Change provider behaviour only to fix a provider bug, never to work around
a fixture.

Write tests that protect against the regressions another agent is most
likely to introduce — not for coverage percentage. **critical: be ruthless
about test count.** Keep only tests that exercise an interesting or
difficult bit of logic (a decision table, a merge rule, a fallback path, a
guard). Delete straight plumbing tests (field-to-key mapping, setters,
error-string echoes) and anything brittle (mocked library classes, exact
message prefixes). One test per rule; fold related assertions together.

The most valuable test runs a real scenario across components: the value
goes to YBA, YBA stores and returns it, `Read` writes state, and Terraform
plans again. Unit tests against a fake YBA that echoes values unchanged
cannot catch a bug in that cycle. So write acceptance configs with
realistic, adversarial values, not minimal ones. The SDK plans after every
step and fails on any diff, so a value that YBA masks, normalizes or
re-encodes on read fails there. For each user-controlled string or map,
find YBA's transform rules in the yugabyte-db source and put a value that
triggers each rule into the config. Examples: a map key that YBA masks as a
credential (`api_owner`, `team_key`), a value shorter than five characters,
PEM or JSON that YBA re-encodes, a certificate chain with an intermediate
CA, a config shape where a majority or tie rule applies, mixed case, and a
reordered list.

Cover import in every importable resource's acceptance test with
`acctest.ImportPlanSteps` and the config that created the resource. The
steps import, compare the imported state with the created state, and plan
the same config, which fails on any diff. A test asserts a clean plan after
import; keep the create config unchanged for the import, with no added
`lifecycle` block. An `ImportPlanOptions.VerifyIgnore` entry, or an
`ignore_changes` in docs or tests, is only for a value that YBA cannot
return (a masked credential, a value that only the config holds). Put the
evidence in a code or test comment at the entry: the YBA GET response, or
the yugabyte-db source line that masks or omits the value. The public docs
state only the consequence and the workaround.

## Git

- Imperative-mood commit messages, no `Fix:` / `Feat:` prefixes.
- **Never** add commit trailers (`Made-with`, `Co-authored-by`, etc.).
  The Cursor CLI injects `Made-with: Cursor` automatically; strip it
  with `git commit --amend -m "$(git log --format=%B -1 | sed
  '/^Made-with:/d')"` before every push.
- **critical: rebase feature branches on `main`; a merge commit is never
  acceptable.** Amending or rewriting pushed commits on a feature branch for
  a cleaner history is fine; force-push the branch with `--force-with-lease`.
- After a rebase, check each resource that the rebase brings in against the
  rules that the branch adds to `AGENTS.md` or `REVIEW.md`, and fix the gaps
  in the branch.
- Never force-push to `main`, never `--no-verify` without explicit operator
  approval.

## Release

**critical: check the public docs before you push a stable tag (`vX.Y.Z`
with no suffix).** The Terraform Registry freezes the docs of each version,
and a publisher cannot remove a version, so an error stays on that version's
page and only a new release corrects it.

- Read the `CHANGELOG.md` entry for the release beside `templates/index.md`
  and `README.md`. Every resource, data source, cloud, key management service
  and minimum version that the entry adds must also be in each list and
  sentence there that names its kind. `make lint` compares only the resource
  and data source lists with the pages in `docs/`.
- Search `templates/` and `README.md` for claims about status (`Early Access`,
  `known issues`, `undergoing`, `not supported`) and confirm that each one is
  still true for this release.
- Merge the corrections before you tag. When the operator asks for the tag
  while a correction is open, name the correction, say that it cannot be made
  after the tag, and tag only after a clear yes to that point.

## Secrets

Never commit API keys, tokens, service-account JSON, `.tfvars` with real
credentials, private keys, or any `*.secret*` / `*credentials*` /
`.env*` file. If a stack trace contains a secret, redact it before
including it in any response or log line.

## Self-Learning

When the operator corrects you, record the correction in both places
before you finish: the general rule here, committed with the code change,
and a memory in the Meko datapack below. Mark repeated or emphasised
corrections **critical** in bold. A correction that only a reviewer can
judge (no linter or CI check can enforce it) goes in `REVIEW.md` instead,
as the general rule it teaches; **critical: `REVIEW.md` never cites an
issue, PR or date.** `AGENTS.md` and `REVIEW.md` are the only tracked
convention files (a local, gitignored `CLAUDE.md` may `@AGENTS.md` to load
it into Claude Code; durable cross-session memory lives in the Meko
datapack below).

## Meko (memory & knowledge)

When using Meko MCP tools in this repository, **default to the
`terraform-provider-yba` datapack**:

- `datapack_id`: `c6ffd40e-a627-4381-ad61-92cacad888a2`
- `agent_id`: `claude_code:terraform-provider-yba` (set by the SessionStart hook)

Use this datapack for all datapack-scoped operations — `knowledgebase_search`
and any memory/knowledge reads or writes that accept a `datapack_id`. Only
fall back to the common `meko_agent` bucket for genuinely cross-project facts
(user identity, global preferences).
