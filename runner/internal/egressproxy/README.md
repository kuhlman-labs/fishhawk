# runner/internal/egressproxy

Acceptance-stage egress containment (E31.4 / #1532, ADR-050): a
default-deny filtering proxy plus the allow-listed invocation
environment that together bound what an acceptance agent can reach.

## Spec grammar (workflow-v1.3)

`egress.target_hosts` on an acceptance stage
(`docs/spec/workflow-v1.schema.json` `$defs/stage_egress`; Go type
`spec.StageEgress`). `backend/internal/spec/validate.go` rejects
`egress` on any non-acceptance stage — the ADR-050 binding. Entries are
host or host:port, schema-pattern-enforced (no scheme, path, or
wildcard); they are the ONLY customer-controlled slot of the
allow-list.

**Enforcement boundary (E53.5 / #2228).** This proxy enforces the
ACCEPTANCE stage's allow-list ONLY. workflow-v2 generalized the `egress`
grammar (and its `permissions.network` spelling) off the acceptance-only
binding, so a NON-acceptance stage may now DECLARE `egress` /
`permissions.network` — but that declaration is declaration-only,
surfaced and audited, and is **not routed to this proxy** (not enforced
until E51 #2133). `permissions.network` is normalized into `Stage.Egress`
at parse time, so an acceptance stage declaring either spelling reaches
`BuildAllowlist` through the same `resolveAcceptanceEgressTargetHosts`
seam and is enforced identically; a non-acceptance stage's declaration
never reaches this package.

## Codex host login

[ADR-172](../../../docs/adr/172-codex-acceptance-login.md) permits one
additional model destination for local Codex acceptance. A trusted runner
launcher must supply exactly `FISHHAWK_ACCEPTANCE_CODEX_CHATGPT=1`.
Keep it out of workflow targets and candidate-controlled configuration.
The [development dispatcher](../../../scripts/README.md) snapshots the
operator environment before reading checkout settings.

The runner requires automatic credential isolation and the
`model_credential_not_env_carried` fallback. An environment-carried
OpenAI key, including a target passthrough key, excludes the grant.
The fallback cannot identify a file-based key or prove subscription
status. GitHub Actions, GitLab CI and a nonempty `CI` marker exclude it.
The operator must keep this setting off other CI and untrusted launchers.

The runner adds only `chatgpt.com:443` to a private list after rebinding
the preview target. The proxy and sandbox consume that same list.
The common model list stays unchanged. Without an OS wrapper the runner
closes the expanded proxy and fails before spawning the agent. The agent
never receives the switch. A grant does not admit another port, a
subdomain or a separate login refresh endpoint.

**Validation and rollback**

1. With authorization, start the trusted dispatcher with the setting and
   a dedicated subscription profile. Record the deployed runner revision.
2. Check `acceptance_codex_chatgpt` for `granted=true`, the proxy log
   for admitted model traffic and `acceptance_target_verified` for the
   expected commit. Require a signed verdict with evidence. A login error
   leaves validation incomplete. Renew outside the run if necessary.
3. Remove the setting and restart the dispatcher through the guarded
   deployment process. Check a fresh invocation without a separately
   declared grant for restored denial. Do not restart beside live runs.

## Egress proxy

- `Start(Config)` binds a default-deny filtering proxy on
  `127.0.0.1:0`.
- `BuildAllowlist(targetHosts, backendURL)` composes the three ADR-050
  destination classes: spec targets + `DefaultModelHosts` + the backend
  host.
- CONNECT tunnels admit/deny by host:port (the TLS payload stays
  opaque); absolute-form plain HTTP forwards likewise.
- Host-only entries admit default ports (80/443) only.
- **Anti-rebinding**: hostname resolutions are PINNED at first use for
  the proxy lifetime, and a public hostname resolving to
  loopback/private/link-local space is refused. IP-literal and
  localhost entries dial as declared (the dev-loop target).
- Denials are `403` naming the destination and the allow-list contract.
- **Verb-level deny on an admitted host (E72.13 / #3500).** Plain-HTTP
  forwards that pass the host match are additionally screened by
  `DeniedVerb` against the fixed `deniedVerbs` table BEFORE `RoundTrip`,
  so the upstream never sees a denied verb (CONNECT tunnels are opaque and
  unchanged). Paths are `path.Clean`'d and matched segment-wise, with
  `{id}` admitting any single non-empty segment (the ROUTE is denied, not
  an id format — a trailing slash or a non-UUID id cannot dodge a row).
  The table:

  | Method | Path | Condition |
  |---|---|---|
  | `POST` | `/v0/runs` | — |
  | `POST` | `/v0/runs/{id}/stages/{id}/host-dispatch` | — |
  | `POST` | `/v0/runs/{id}/auto-drive` | — |
  | `POST` | `/v0/campaigns` | — |
  | `POST` | `/v0/campaigns/{id}/runs` | — |
  | `POST` | `/v0/campaigns/{id}/resume` | — |
  | `POST` | `/v0/tokens` | — |
  | `POST` | `/v0/tokens/login` | — |
  | `POST` | `/mcp` | `Mcp-Name` header is one of `fishhawk_start_run`, `fishhawk_run_stage`, `fishhawk_dispatch_stage`, `fishhawk_run_children`, `fishhawk_drive_run`, `fishhawk_start_campaign`, `fishhawk_start_campaign_item_run`, `fishhawk_resume_campaign` |

  Denials reuse `deny()` → `403` naming the verb and the ADR-050
  contract. `TestForward_DeniesRunMintingVerbs` drives a real proxy in
  front of a hit-counting upstream: one case per row with zero upstream
  hits, plus forwarded positive controls (`GET /v0/runs`,
  `POST /v0/runs/{id}/trace`, `POST /mcp` with `Mcp-Name: fishhawk_get_plan`).

  **This layer is defence in depth, NOT the control.** Three bypasses are
  structural and stated here so nobody leans on it:

  1. **Loopback is never proxied by a Go client.** `net/http`'s
     `ProxyFromEnvironment` delegates to `golang.org/x/net/http/httpproxy`,
     whose `Config.ProxyFunc` documents that a `localhost` or loopback
     `req.URL.Host` returns a nil proxy URL regardless of `HTTP_PROXY` /
     `NO_PROXY`. So `bin/fishhawk`, `bin/fishhawk-mcp` or any Go binary
     dialing `localhost:8090` from the sandbox reaches the preview
     DIRECTLY and this table never sees the request. The table binds
     curl-shaped clients (curl honours `http_proxy` for localhost when
     `no_proxy` is empty, which `acceptenv` sets) and nothing more.
  2. **The `Mcp-Name` header is client-supplied.** The `/mcp` row keys on
     it because the JSON-RPC body is opaque to the proxy; a client that
     OMITS the header, or sends a read-only tool's name while the body
     calls `fishhawk_run_stage`, is forwarded. `TestDeniedVerb_Table`'s
     "mcp no header passes" / "mcp read tool passes" cases pin that
     behaviour as the documented residual, not as a guarantee.
  3. **HTTPS CONNECT tunnels are opaque to the verb table.** `DeniedVerb`
     screens absolute-form plain-HTTP forwards only. An admitted `https://`
     destination — the Fishhawk backend entry when `--backend-url` is
     https, every model host, any https spec target — is reached through a
     CONNECT tunnel whose TLS payload the proxy cannot read (see the
     CONNECT bullet above: "the TLS payload stays opaque"), so a
     `POST /v0/runs` or `POST /mcp` carried inside that tunnel is never
     matched against the table — the proxy admits by host:port and
     forwards the bytes. `TestForward_DeniesRunMintingVerbs` is a
     plain-HTTP-only pin; nothing pins the tunnel because nothing can.

  The AUTHORITATIVE control is server-side: a dev-mode `fishhawkd`
  (`FISHHAWKD_DEV_FIXTURES` / `FISHHAWKD_DEV_STUB_FORGE` — what
  `scripts/dev preview` runs) refuses its host-dispatch spawn marker for
  EVERY caller, identity-independent, with `403
  host_dispatch_refused_dev_mode` and a `host_dispatch_refused` audit row
  (`backend/internal/server/devmode.go`), stamps `forge_writes:
  "deny"` onto every prompt response so a runner that is somehow spawned
  refuses pre-spawn anyway, and advertises `/healthz` `dev_mode: true`,
  which the runner probes once pre-spawn on BOTH launch paths so a
  DIRECTLY-launched runner (`--prompt-file`, no prompt fetch, scrubbed env)
  refuses too (E72.16 / #3510; `runner/README.md` §
  `FISHHAWK_FORGE_WRITES`).

## Invocation env (`runner/internal/acceptenv`)

`acceptenv.Env(base, proxyURL, opts...)` builds a default-deny allow-list of:

- system essentials;
- the model credentials (the one surviving secret class):
  `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, and `CLAUDE_CODE_OAUTH_TOKEN`
  (E72.40 / #3792 — the inference-only token `claude setup-token` mints,
  so the agent authenticates without the host keychain). Admission is
  independent of credential isolation and inert when unset;
- operator-declared target creds via the
  `FISHHAWK_ACCEPTANCE_ENV_<NAME>` passthrough (prefix stripped; a
  passthrough colliding with a denied key or a proxy var is REFUSED and
  reported, never honored). When credential isolation is active
  (`acceptenv.WithCredentialIsolation()`, passed by the runner only while
  `FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION` is not `off`), a passthrough
  named `HOME`, `XDG_CONFIG_HOME`, `XDG_CACHE_HOME`, `XDG_DATA_HOME`,
  `XDG_STATE_HOME`, `XDG_RUNTIME_DIR`, `GH_CONFIG_DIR`,
  `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `SSH_AUTH_SOCK` or any `GIT_CONFIG*`
  name (any letter case) is REFUSED the same way, and
  `acceptenv.IsolateCredentials` then points HOME/XDG/`GH_CONFIG_DIR` at
  the synthetic home and pins `GIT_CONFIG_GLOBAL=/dev/null` +
  `GIT_CONFIG_NOSYSTEM=1`. Under `off` those names pass through as before
  (`TestEnv_CredentialLocatorRefusalIsConditional`);
- `HTTP(S)_PROXY` / `ALL_PROXY` (both cases) pointed at the proxy, with
  `NO_PROXY` cleared;
- `FISHHAWK_FORGE_WRITES=deny` (E72.13 / #3500), a FIXED injection never
  copied from the base env: a descendant `fishhawk-runner` that INHERITS
  the env refuses pre-spawn (`runner_failed forge_writes_denied`,
  category C). Inheritance is NOT the control that confines descendants
  (#3393 — an `env -i` spawn sheds it); the OS-level net sandbox below is. A passthrough named
  `FISHHAWK_FORGE_WRITES` (any case) is REFUSED and reported exactly like
  a proxy-var passthrough; a base-env value is dropped by the allow-list,
  so the injected deny is the only entry under that name
  (`TestEnv_InjectsForgeWritesDeny`, `TestEnv_RefusesForgeWritesPassthrough`,
  `TestEnv_DropsBaseForgeWritesValue`).

`FISHHAWK_API_TOKEN` is never present — the acceptance agent holds NO
MCP token (ADR-050 decision 2); evidence ships signature-authed.

## Consumer and residual risk

The E31.7 runner acceptance executor (#1535) calls `BuildAllowlist` →
`Start` → `acceptenv.Env` around the acceptance invocation.

Proxy env binds cooperating clients only. The raw-socket / cleared-env
bypass — a descendant that never reads `HTTP(S)_PROXY`, the #3393
incident shape — is CLOSED on macOS by `runner/internal/netsandbox`
(E72 / #3393): the acceptance spawn is wrapped in `sandbox-exec -p
<profile>`, a Seatbelt profile inherited by every descendant that denies
every outbound IP connection except this proxy's loopback port and the
allow-list's loopback entries, so the only route out is THROUGH this
proxy. It remains a residual on Linux (no equivalent ships; the runner
logs `acceptance_net_sandbox_unavailable` there — see the netsandbox
README) and for unix-domain sockets. Documented as a security invariant
in `docs/ARCHITECTURE.md` §6. The verb-level deny table above adds two
more stated residuals (Go loopback bypass, `Mcp-Name` omission / spoof),
which is why the server-side dev-mode refusal, not this proxy, is the
control that closed #3500.

## Acceptance containment posture (Rule-of-Two, ADR-050 / #1532)

The acceptance agent is the one agent that deliberately assembles all
three lethal-trifecta legs — code execution + network + credentials
against a running instance rendering untrusted data — so it is treated
as prompt-injected and contained on every leg:

- **Egress** is default-deny through the proxy above; the allow-list is
  the spec-declared `egress.target_hosts` + runner model destinations
  + Fishhawk backend (CONNECT-tunneled, DNS-pinned, rebinding-shaped
  resolutions refused).
- **Credentials** are minimized via `acceptenv` (model key +
  operator-declared `FISHHAWK_ACCEPTANCE_ENV_*` target creds only; no
  MCP/Fishhawk token — evidence ships signature-authed; repo/deploy/
  broad-API tokens denied, and the deny set outranks the passthrough).
- **Authority** is advisory. The agent cannot merge or approve. For the
  opt-in above, the shared origin also exposes other services at that
  destination. HTTP and CONNECT authorization cannot constrain paths in
  TLS. Operators must accept the risk to readable files and sessions on
  that account. A separate login profile alone cannot isolate local files.

## Downstream free-text containment (E31.8 / #1613)

The acceptance verdict's free-text evidence fields (`observed` /
`expected` / `steps_taken` / `expectation_basis` / `repro_handle`) are
attacker-influenceable. When class-1 triage
(`synthesizeAcceptanceConcerns`) routes a failed criterion into an
implement fix-up concern, that concern is provenance-marked
(`planreview.Concern.Provenance = ConcernProvenanceAcceptance`, a
server-internal marker never exposed in `VerdictSchema()`) and the
fix-up prompt renderer (`prompt.writeFixupConcerns`) routes its text
through the same `sanitizeUntrustedComment` quarantine envelope
(structure-neutralized, `| `-quoted, DATA-not-instructions framing)
instead of the trusted MANDATORY / win-on-conflict fix-up framing —
closing the injected-acceptance-agent → binding-implement-instruction
chain. Operator/reviewer-authored fix-up concerns (empty provenance)
render byte-identically on the trusted path.
