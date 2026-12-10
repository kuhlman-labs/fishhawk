# `gateiso` — gate isolation for untrusted gate commands (ADR-063 / [#2127](https://github.com/kuhlman-labs/fishhawk/issues/2127), [E51.1 / #2134](https://github.com/kuhlman-labs/fishhawk/issues/2134))

The pure pieces of the runner's gate-isolation layer: safe container-runtime
detection over the EFFECTIVE endpoint, the mode × profile × runtime selection
policy, the container argv/env builder with its resolved-path socket-mount
guard, the throwaway-clone materializer, the Linux no-network sandbox, the
per-exec build-cache posture, the per-exec gate services and caller
passwd entry (#2137), and the declared per-project gate image — its policy,
the static Dockerfile guard and the pull/build resolution argv (E51.3 / #2136,
§ "Declared gate image"). Nothing here executes a gate. The runner wires
every piece at its ONE gate-exec seam — `runner/cmd/fishhawk-runner/main.go::runBoundedGateArgv`
(`gateisolation.go` carries the runner-side glue) — so the verify gates,
`diff_coverage` and the auto-format absorb inherit isolation together and
there is still no second exec path.

## Environment variables (read by the runner at startup)

| Variable | Values | Default | Meaning |
|---|---|---|---|
| `FISHHAWK_GATE_ISOLATION` | `auto` \| `container` \| `clone-sandbox` \| `clone` | `auto` | the isolation mode (`ParseMode`; an unknown value is a startup config error naming the valid values) |
| `FISHHAWK_GATE_IMAGE` | an image reference | empty | the image the container path runs the gate in when the stage declares no `gate_container` (a declared one beats it, § "Declared gate image"); empty means the container path is UNAVAILABLE, so a default runner never pays the per-exec cache cost below. For THIS repository the recommended image is the in-repo, pin-checked `fishhawk-gate` (`deploy/gate-image/README.md`, E51.17 / #3966), digest-pinned. **For this repository, set it ONLY together with `FISHHAWK_GATE_SERVICES=postgres`:** without the service, `auto` prefers the container path, where `pgtest` fails closed (`FISHHAWK_GATE_CONTAINER=1`, no database) and every verify is red. This repository runs it as `fishhawk-gate:local` (§ "Gate services (#2137)", Activated) |
| `FISHHAWK_GATE_SERVICES` | comma list; only member `postgres` | empty (none) | services the CONTAINER path provisions beside each gate exec (`ParseServices`; an unknown member is a startup config error naming the variable and the valid value; duplicates collapse). Ignored, with one `gate_services_ignored` log line, on every other path. Future spec mapping: #2136's workflow-v2 `gate_container.services` |
| `FISHHAWK_GATE_POSTGRES_IMAGE` | an image reference | `postgres:16.16-alpine` (`DefaultPostgresImage`) | the Postgres service image; pin it by DIGEST (`postgres@sha256:…`) — the image runs as a service beside every container gate. **Floor: PostgreSQL 16 or newer.** The gate role holds `CREATEROLE`, which only 16 bounds, so the bootstrap's version guard fails an older image (category C, the gate never runs; § "Gate services (#2137)", Least privilege) |
| `FISHHAWK_DEPLOYMENT_PROFILE` | `local` \| `self-hosted` \| `hosted` | `local` | the runner-DECLARED deployment profile (`ParseProfile`); `hosted` forbids every non-container path |
| `FISHHAWK_GATE_IMAGE_ALLOWLIST` | comma/whitespace list of registry hosts, namespace prefixes, repositories, exact digests | empty (no allowlist) | the operator image allowlist a DECLARED `gate_container` image, and every base of a declared build, must pass (`ParseAllowlist`; grammar in § "Declared gate image"). An invalid entry is a startup config error naming it. Never applied to `FISHHAWK_GATE_IMAGE` (operator-chosen) |
| `FISHHAWK_GATE_BUILD` | `allow` \| `deny` | empty = the profile default (`hosted` deny, `local`/`self-hosted` allow) | whether a declared `gate_container` `dockerfile`/`context` build may run (`ParseBuildPolicy`; any other value is a startup config error) |
| `FISHHAWK_GATE_CACHE` | `process` \| `off` | `process` | the container path's `GOCACHE` / golangci-lint cache posture (`ParseCacheMode`; any other value is a startup config error naming it and both valid values): `process` keeps them in ONE named volume per runner process, `off` keeps the pre-#3967 per-exec cold caches (also the measurement's cold arm). § "Persistent cache volume" |
| `FISHHAWK_GATE_MEMORY` | a positive whole number with an optional `b`/`k`/`m`/`g` suffix (case-insensitive), at least `6m`, e.g. `6g` | empty (unbounded) | the CONTAINER path's per-container memory bound (`ParseMemory`; a value outside the grammar, below `6m` or overflowing is a startup config error naming the variable and the value). Applied as `--memory` to EACH gate container AND each Postgres gate service, independently. Ignored, with one `gate_bounds_ignored` log line, on every other path. § "Resource bounds (#5663)" |
| `FISHHAWK_GATE_CPUS` | a decimal with at most two fractional digits, at least `0.01`, at most the RUNNER host's CPU count, e.g. `4` or `1.5` | empty (unbounded) | the CONTAINER path's per-container CPU bound (`ParseCPUs`; any other value is a startup config error naming the variable and the value). Applied as `--cpus` to each gate container and each Postgres service, and lowers the gate's `GOMAXPROCS` / `FISHHAWK_TEST_P` defaults. The startup check compares against the runner host's CPUs, NOT a container VM's. Ignored off the container path (`gate_bounds_ignored`). § "Resource bounds (#5663)" |
| `FISHHAWK_GATE_DOCKER_CONFIG` | an absolute path to a docker config dir | empty (the runner-owned anonymous config) | an operator-prepared docker config dir the container path's runtime CLI calls use for registry credentials (`LoadOperatorDockerConfig`: absolute, a directory, a `config.json` whose top level is a JSON object, helper names matching `^[A-Za-z0-9._-]+$`; any defect is a startup config error naming the variable). Validated at startup, never removed. Unset, every runtime call runs credential-free. § "Runtime CLI credentials" |
| `FISHHAWK_TEST_OVERLAP` | `0` \| `1`, surrounding space trimmed | empty = `DefaultTestOverlap` (`0`: verify gates run the sequential loop) | `scripts/test`'s module-lane switch (#5819): `1`, the operator's opt-in (`.env` plus a stack reload), runs backend at `-p FISHHAWK_TEST_P` beside one `-p 1` lane of the other go.work modules, `0` the sequential loop. The runner's default deliberately differs from standalone `scripts/test`, which overlaps unless the value is exactly `0`. Read by `configureGateIsolation` through its INJECTED `getenv` (`ParseTestOverlap`; any other value is a startup config error naming the variable and the value) and pinned into EVERY gate on every path, not only the container path: `runBoundedGateArgvDisposed` appends it after the caller's extras (container, clone, clone-sandbox) and `runVerifyGate` applies `WithTestOverlapEnv` (the working-tree gate). No allow-list admits it, so an ambient or caller-supplied value never decides it. The host dispatcher carries it (`scripts/dev` `_HD_ENV_PASSTHROUGH`); it takes effect at the next stack reload. `scripts/README.md` § "Module lanes (#5819)" |

A config error (bad mode/profile, an unknown `FISHHAWK_GATE_SERVICES` member,
an invalid `FISHHAWK_GATE_IMAGE_ALLOWLIST` entry, `FISHHAWK_GATE_BUILD` or
`FISHHAWK_GATE_CACHE` value, a defective `FISHHAWK_GATE_DOCKER_CONFIG`, an
invalid `FISHHAWK_GATE_MEMORY`, `FISHHAWK_GATE_CPUS` or `FISHHAWK_TEST_OVERLAP`
value, or `hosted` with an explicit `clone` / `clone-sandbox` —
`ProfileForbidsFallback`) fails the runner at startup with
`runner_failed reason=config` BEFORE any backend contact. A valid config logs
`gate_isolation_configured` (mode, profile, image, credentials
(`anonymous` | `operator_config`), services, postgres_image, memory, cpus
(the normalized bounds, empty when unbounded),
allowlist_entries, build, cache — `cache` is the LAST field); the first gate exec logs `gate_isolation_selected`
carrying the whole `Selection` JSON (path, mode, profile, image, the classified
runtime including its endpoint, the sandbox probe, the reason, and — on the
container path only, stamped by the runner, never by `Select` — `credentials`). The same
selection is recorded on the gate evidence once a gate reaches the exec seam
(#2135, see § "Evidence" below). A bounded runner whose selection is not the
container path logs `gate_bounds_ignored` (memory, cpus, path) once: only the
container path can apply the bounds.

**Documented residual (test-pinned, approval condition 6 of #2134): the profile
is declared, not detected.** A hosted deployment that forgets
`FISHHAWK_DEPLOYMENT_PROFILE=hosted` gets the `local` default and therefore
fallback, not refusal. The mitigations are the two log lines above, the #2135
evidence and the deployment docs
([`docs/deploy/self-hosted.md`](../../../docs/deploy/self-hosted.md) §
"Runner gate isolation (ADR-063)" and
[`docs/deploy/hosted-regional.md`](../../../docs/deploy/hosted-regional.md) §
"Runner gate isolation under hosted", which tell every hosted runner host to
set it). Do not widen this into detection silently.

## Selection (`select.go`)

`Select` is PURE over `Inputs{Mode, Profile, Image, Runtime, Sandbox, Build,
ImageSource, PolicyRefusal, PolicyWarning}` — no probe, no filesystem, no
environment — and returns a `Selection` whose `Path` is one of `container`,
`clone-sandbox`, `clone`, `refused`. The container path requires
`Runtime.Safe && (Image != "" || Build)`. A non-empty `PolicyRefusal` (a
declared `gate_container` the image policy refused, § "Declared gate image")
refuses under EVERY mode and profile with `container_unavailable: not
attempted: gate_container policy refused`, and never substitutes the
`FISHHAWK_GATE_IMAGE` image.

| Mode | container available | container unavailable, profile ≠ hosted | container unavailable, profile = hosted |
|---|---|---|---|
| `auto` | container | clone-sandbox when the probe says available, else clone | **refused** (reason names what is missing: the runtime verdict and/or the empty image) |
| `container` | container | **refused** | **refused** |
| `clone-sandbox` | clone-sandbox when available, else refused | same | **refused** (and a startup config error) |
| `clone` | clone | clone | **refused** (and a startup config error) |

`hosted` never executes an untrusted gate outside a container: the fallback
paths share the host filesystem and daemon sockets with the runner.

**`ContainerUnavailable` and `Class` (#2135).** Every non-container outcome
sets `Selection.ContainerUnavailable` (`container_unavailable`, omitempty):
what the container path lacked (`containerMissing` — the runtime verdict
and/or the empty image) for `auto` and `container`, or `not attempted:
mode=<m> selects a fallback path` for an explicit `clone` / `clone-sandbox`
(and `not attempted: unknown isolation mode "<m>"`). It is empty on the
container path. `Path.Class()` maps a path to the coarse
`container | fallback | refused` vocabulary: `container` → container,
`clone-sandbox` / `clone` → fallback, `refused` → refused, anything else → "".
Pinned by `TestSelect_ContainerUnavailable` and `TestPathClass`.

**`DeclaredUnhonored` (E51.3 / #2136).** A DECLARED source (`stage` or
`workflow`) landing on `clone-sandbox` or `clone` sets
`declared_unhonored: gate_container declared (<source>) but not honoured:
<container_unavailable>; the gate ran on the host toolchain`, and the runner
logs `gate_container_unhonored`. An env-sourced fallback carries no marker.
Under `hosted` a declared image is never run on the host — every non-container
path is already refused. Pinned by `TestSelect_DeclaredUnhonoredMarker`.

## Evidence (#2135)

The runner (`runner/cmd/fishhawk-runner`) records the selection only when a
gate REACHES the exec seam (`runBoundedGateArgvDisposed`, refusal included) —
not inside `selection()`, which also has a non-exec caller (the committed-tree
gate's lock-path decision). At pack time it folds the recorded selection into
the `gate_evidence` trace event as a flat, pre-redacted `gate_isolation`
member (path, class, mode, profile, image, runtime kind/safe/reason/version/
rootless, runner-in-container, sandbox availability/reason, reason,
container_unavailable; the endpoint's raw value and socket path are NOT
carried). The member comes only from that record — a `gate_isolation`-kind
event in the stream is never folded. Absent when no gate reached the seam
(plan stages, the working-tree verify gate, a nil state), so those payloads
stay byte-identical. The wire shape is pinned cross-module by
`testdata/wire/gate_isolation_evidence.json` (one member per class, plus the
three `gate_container` members below) and the `gate_isolation_evidence`
`ModeExact` pair in `backend/internal/wirecontract`.

**Declared-image fields (E51.3 / #2136), all omitempty** so a stage with
neither a declared block nor `FISHHAWK_GATE_IMAGE` has a member byte-identical
to its #2135 form (an env-image stage's member gains `image_source: "env"`):
`image_source` (`stage` |
`workflow` | `env`), `image_digest` (the registry digest a pulled image ran
by), `image_id` (the runtime's local image id — opaque, recorded, never
compared: on a containerd image store it is an index digest, AGENTS.md trap
#3530), `build_dockerfile` / `build_context` / `build_context_digest` (an
in-repo build), `distinct_images_count`, `policy_warning` and
`declared_unhonored`. The image fields describe the **final deciding gate**:
the LAST verify gate (`runVerifyCommittedTree`, the gate whose outcome decides
the push or the failure) to reach the container path; a non-deciding gate
(`diff_coverage`, the auto-format absorb) is used only when no verify gate ran
there, and a deciding gate whose resolution FAILED leaves the image fields
empty rather than inheriting an earlier gate's image. `distinct_images_count`
is set only when the stage's gates ran in more than one distinct image
(`ResolvedImage.Identity`: registry digest, else build content digest, else
local id). Free text is redacted then bounded like every sibling field. The
shared golden's `container_declared`, `container_build` and
`fallback_declared_unhonored` members are produced by the real `Select` and
`EvaluateImagePolicy`; the backend embeds the struct in the
`gate_isolation_recorded` audit payload, so the fields reach
`GET /v0/runs/{id}/audit` unchanged (`TestTraceUpload_GateIsolationDeclaredPayload`).
The gate view's `gate_isolation` block does not carry them yet.

## Declared gate image (`gate_container`, E51.3 / [#2136](https://github.com/kuhlman-labs/fishhawk/issues/2136))

A workflow-v2 spec may declare the image every gate of a stage runs in —
`gate_container: {image: <ref>}` or `{dockerfile: <path>, context: <path>}`,
at workflow level with a per-stage override (shape:
`docs/spec/workflow-v2.md` § "Gate container"). The backend resolves the
effective block by stage IDENTITY and serves it on the stage prompt
(`gate_container`, with its `source`); `run()` declares it right after the
prompt fetch, before any gate. A declaration arriving after the selection was
decided is ignored with a `gate_container_declaration_ignored` line.

**Precedence:** stage `gate_container` > workflow `gate_container` >
`FISHHAWK_GATE_IMAGE` > the clone-sandbox / clone fallback. A declared
source never falls back to the env image — not on a policy refusal, a pull
failure or a build failure.

**Image policy (`imagepolicy.go`, `EvaluateImagePolicy`)** — every refusal
holds under every mode, is category C, and never reaches the fix agent:

| Request | `local` | `self-hosted` | `hosted` |
|---|---|---|---|
| `FISHHAWK_GATE_IMAGE` (env) | allowed, unchecked | allowed, unchecked | allowed, unchecked |
| declared image, digest-pinned, empty allowlist | allowed | allowed | **refused** |
| declared image, allowlist permits it | allowed | allowed | allowed (must be pinned) |
| declared image, allowlist configured and does not permit it | **refused** | **refused** | **refused** |
| declared image, tag-only | allowed + `policy_warning` | allowed + `policy_warning` | **refused** |
| declared build, builds disabled (`FISHHAWK_GATE_BUILD=deny`; the `hosted` default) | **refused** | **refused** | **refused** |
| declared build, empty allowlist | allowed, bases unconstrained | allowed, bases unconstrained | **refused** |
| declared build, allowlist configured | every base must pass it | every base must pass it | every base must pass it AND be digest-pinned |
| both sources, half a dockerfile/context pair, a `..` or absolute path | **refused** | **refused** | **refused** |

**Allowlist grammar (`ParseAllowlist`).** Entries separated by commas and/or
whitespace, each exactly one of: a registry host (`ghcr.io`, `registry:5000`,
`localhost`, `localhost:5000` — host and port compared exactly); a namespace
prefix with a trailing slash (`ghcr.io/org/`, matched on whole path components,
so it never permits `ghcr.io/organization/x`); a repository
(`ghcr.io/org/gate`, `docker.io/library/alpine` — any tag or digest); an exact
digest (`ghcr.io/org/gate@sha256:<64 hex>` — that digest only, never a
tag-only ref). Refused at startup, naming the entry: a single-component bare
name (`alpine` is ambiguous — write `docker.io/library/alpine`), a tag-bearing
entry (mutable), any wildcard, anything unparsable.

**Pulling a declared `image:`** (`resolvePulledImage`). Every runtime call goes
through the endpoint-bound runtime CLI with the runner host's inherited
environment, its docker config PINNED to the one the runner chose (§ "Runtime
CLI credentials", #4046): by default a credential-free config, so only a
public image pulls; with `FISHHAWK_GATE_DOCKER_CONFIG` the credentials that
operator-prepared config holds. The operator's interactive `docker login`
store is never used. Fishhawk passes no credential and the spec cannot carry
one. Under the anonymous posture a pull failure appends the
`FISHHAWK_GATE_DOCKER_CONFIG` remedy to `PullFailedReason`'s text (at the
runner call site, `anonymousPullHint`). A digest-pinned ref is inspected and pulled only
when absent; a tag-only ref is pulled on EVERY gate. Either way the gate runs
by `name@<registry digest>` read back from the inspected `RepoDigests`, so a
concurrent retag cannot change what runs, and a pinned ref must find its own
digest there. Pull is bounded at 10 minutes, inspect at 30 seconds, both
outside the gate timeout. Any pull/inspect failure or timeout, a missing
registry digest, or a pinned digest absent from `RepoDigests` is
`gateUnavailable` (category C). **A declared `image:` must be pullable from a
registry:** a local-only image (built on the host, never pushed) fails the
pull or has no registry digest, and the reason names the remedy — declare
`dockerfile` + `context` to build it in-repo, or have the operator set
`FISHHAWK_GATE_IMAGE` (`PullFailedReason`).

**Building a declared `dockerfile`/`context`** (`resolveBuiltImage`,
`imageresolve.go`, `dockerfile.go`), in order, under TWO separate bounds:
reading the committed source from git, the static guard and materializing the
context share one 20-minute bound (`gateImageBuildTimeout`, armed when
resolution starts), and the build call then gets its OWN
`gateImageBuildTimeout` (20 minutes) — so the worst case is about 40 minutes.
The cache-hit and post-build inspects keep the 30-second inspect bound. All of
it is outside the gate timeout.

1. **Source = the COMMITTED tree at the gate checkout's HEAD**, read from git
   objects (`ResolveBuildSource`), never the working tree — an uncommitted or
   untracked file cannot enter a gate image, and every gate kind on one
   commit sees the same bytes. The context must be a tree, the Dockerfile a
   regular-file blob ≤ 1 MiB; a symlink, a submodule, the wrong type or an
   absent path is `gateRefused`.
2. **Content digest** = a domain-separated sha256 over the context path's git
   TREE id, the Dockerfile's mode + blob id and the optional
   `<dockerfile>.dockerignore` blob id. A tree id covers every byte, path and
   file mode beneath it (a mode-only change moves the digest) and the
   context's own `.dockerignore`, so the digest moves whenever what the
   builder could see moves, and is identical across gate kinds and clones of
   one commit.
3. **Static Dockerfile guard** (`ScreenDockerfile`) on the committed bytes —
   every refusal `gateRefused` BEFORE any build call. It is DENY BY DEFAULT
   and case-insensitive (`add`, `Run`, `from`, `copy --from=` are the same
   instructions), and scans the union of three views (BuildKit-faithful
   logical instructions, heredoc-unaware logical instructions, every physical
   line) so a builder that groups lines differently over-refuses. Refused:
   - a control character other than tab and newline, a CR not followed by
     LF, or any non-ASCII whitespace — BuildKit splits an instruction keyword
     from its arguments on `[\t\v\f\r ]+` and trims Unicode whitespace, so
     `ADD<VT>https://…` or `FROM<FF>image` is an instruction to it; refusing
     these leaves space and tab as the only separators either side sees;
   - a logical line (outside a consumed heredoc body) whose first token is
     not a Dockerfile instruction — refused, never skipped (the builder
     rejects it too, so nothing it would build is refused);
   - a flag token carrying a quote or backslash: the builder's flag lexer
     strips them and keeps a quoted space inside one flag
     (`--mount="type=bind, from=evil/x"`), so the value cannot be classified
     statically;
   - any byte >= 0x80 on an instruction line (comment lines and consumed
     heredoc bodies keep non-ASCII text), and in a flag token in every view:
     BuildKit's flag lexer walks the line BYTE by byte and ends a word on
     0x85 and 0xA0, the UTF-8 continuation bytes of `ą` and `à`, so
     `--mount=type=tmpfs,target=/tà--mount=from=<image>,…` is two mounts to
     it and one flag here (operator-verified against the builder);
   - any parser directive other than `check` — `# syntax=` (selects a
     BuildKit frontend image that can ignore `--network=none`) and `# escape=`
     (changes how the file is tokenized) included;
   - a first non-blank, non-shebang line that is neither a `#` comment nor a
     Dockerfile instruction (a `// syntax=` or JSON `{"syntax": …}` first
     line);
   - an ADD source that is not a plain relative in-context path: one carrying
     `$` (expanded before the builder classifies it), `://`, `@`, `.git`, `:`,
     a host-shaped first component (contains a dot), an absolute path, a
     backslash, a `..` segment, or shell-significant characters — mirroring
     BuildKit's remote-source rules (http(s) URLs and scheme-less / scp-like
     git remotes), and refusing when in doubt; COPY sources get the same
     clean-relative-path rule;
   - `RUN --network=` anything but `none`, `RUN --security=insecure`, a
     malformed `RUN --mount`, a URL-bearing `FROM` / `COPY --from=` /
     `RUN --mount from=`, a non-standalone heredoc token;
   - under `hosted`, `RUN --mount=type=cache` (a cache mount persists on the
     shared daemon across builds and projects);
   - with an allowlist configured, every base — `FROM`, `COPY --from=<image>`,
     `RUN --mount=…,from=<image>`; stage names, `COPY --from` stage indexes
     and `scratch` are not bases, while a digits-only `RUN --mount from=` IS
     an image (BuildKit resolves a mount source by stage name only, so
     `from=0` pulls `docker.io/library/0`) — must pass it, a variable-bearing base (`$`) is refused
     (not statically checkable), and under `hosted` every base must be
     digest-pinned.
4. **Cache:** the image is tagged `fishhawk-gate-build:<digest hex>` with
   labels `fishhawk.gate-build=1` and
   `fishhawk.gate-build.context-digest=sha256:<hex>`; an inspect hit on that
   tag skips the build (so two gate kinds on one commit build once).
5. **Build:** the committed context is materialized into a throwaway dir
   (bounded at 50,000 entries / 1 GiB, checked before anything is written;
   over it is `gateUnavailable`, narrow the context) and built with
   `build --network=none`, the builder applying the context's `.dockerignore`
   (or `<dockerfile>.dockerignore`) to what it sends. A symlinked root ignore
   file is refused. Any build failure or timeout — including a RUN step the
   tree broke — is `gateUnavailable` (category C): a red build costs an
   operator retry, never a verified-tree bypass.

Build tags accumulate one per distinct content digest; prune them with
`docker image prune -a --filter label=fishhawk.gate-build=1` (pruning is
documented, not automated). `context: '.'` puts the whole repository in the
digest, so every commit is a new build — declare the narrowest context that
holds the Dockerfile's inputs.

**Seam.** `diff_coverage` and the auto-format absorb reach the same exec seam
as the verify gates, so they run in the declared image too; there is no
`diff_coverage`-specific image rule. The `FISHHAWK_GATE_IMAGE` EXEC path is
unchanged from its pre-#2136 form (the same container argv, implicit pull
inside the gate timeout, no digest on the evidence). Its RECORDS are not
byte-identical: the `gate_isolation_selected` log line and the
`gate_isolation` evidence now carry `image_source: "env"`. The shared
golden's `container` / `refused` members keep the pre-#2136 shape (an
`image` with no `image_source`), which the runner no longer emits for an
env image; they pin the wire's field set, not the env-image record.

**Honest limits (documented, not closed):**
- **Cache mounts outside `hosted`.** `RUN --mount=type=cache` is accepted
  under `local` / `self-hosted`: the cache persists on the daemon across
  builds and projects, so a build can read a cache another build wrote. That
  is accepted for a single-tenant host; `hosted` refuses it.
- **Build bases are pulled with whatever credentials the pinned docker
  config holds.** Without `FISHHAWK_GATE_IMAGE_ALLOWLIST` (the default in
  `local` / `self-hosted`), a declared build's `FROM` / `COPY --from=` /
  `RUN --mount from=` references are unconstrained, and the daemon pulls
  them through the runtime CLI's bound environment. The agent-writable
  Dockerfile therefore gets (1) a daemon-mediated egress channel to any
  registry host, with data encodable in the host or repository name — under
  every posture, since an anonymous pull still reaches the registry — and
  (2) under `FISHHAWK_GATE_DOCKER_CONFIG` ONLY, read access to any private
  image that operator config holds credentials for, whose contents become
  the gate image's filesystem and can reach gate output. Since #4046 the
  default anonymous config carries no credential, so (2) no longer follows
  from the host's interactive `docker login` store. The mitigation is the
  allowlist: configure `FISHHAWK_GATE_IMAGE_ALLOWLIST` (or
  `FISHHAWK_GATE_BUILD=deny`) on any host, and always alongside an opt-in
  docker config that holds registry credentials; `hosted` requires an
  allowlist for builds.
- RUN steps run as root inside the build sandbox (the GATE runs non-root via
  `--user`; the build does not).
- A base image's `ONBUILD` triggers are not visible to the static scan.
- The scan is a best-effort hedge against builder divergence, not a proof of
  equivalence with every builder (BuildKit, buildah, a future frontend): it is
  designed so a divergence over-refuses, but it can under-refuse a shape no
  view anticipates.
- The Dockerfile is agent-writable: the guard protects the HOST, not the
  verdict — an agent that edits the gate image can change what the gate
  measures, exactly as it can edit the gate command's inputs today.
- Daemon-dependent gates and `services` stay with #2137 / `FISHHAWK_GATE_SERVICES`.

## Safe-runtime detection over the EFFECTIVE endpoint (`runtime.go`)

`DetectRuntime` classifies the endpoint the docker/podman CLI would actually
talk to — not merely whether a binary is on PATH — through an injectable
`Probes` surface (`DefaultProbes` binds the real host; every CLI probe is
bounded by a 15s timeout and a non-answer is UNSAFE, never awaited). Docker is
evaluated first, then podman; the first SAFE verdict wins, otherwise the first
evaluated verdict is returned so the reason names the primary runtime's
defect. `Runtime.Safe` is the single bit `Select` reads; `Reason`, `Endpoint`,
`Rootless`, `RunnerInContainer` and `SocketPath` are evidence recorded beside
it.

`ClassifyEndpoint` accepts ONLY a `unix://` endpoint (or a bare absolute path)
whose path, after `EvalSymlinks`, `Lstat`s as a socket AND dials. `tcp`, `ssh`,
`npipe`, `fd`, `http(s)`, an unparsable value, a missing or non-socket node, and
a refused connection are all `Local=false` with a named reason.

- **docker.** The context is `DOCKER_CONTEXT` else `docker context show`; its
  host is `docker context inspect --format '{{.Endpoints.docker.Host}}'`. The
  candidate set is `{DOCKER_HOST if set} ∪ {context host}` and EVERY candidate
  must classify Local — the detector deliberately does not encode the CLI's
  precedence between the two, so a remote context with no `DOCKER_HOST`, or a
  remote `DOCKER_HOST` over a local context, is UNSAFE either way. Docker
  Desktop's `desktop-linux` context reports a `unix://` socket under
  `~/.docker/run`, so a macOS dogfood host is SAFE (and still selects the
  fallback under `auto` until an image is configured).
- **podman.** `podman info` must report `Host.RemoteSocket.Exists=true` AND
  `Host.Security.Rootless=true`, and the connection podman would use
  (`CONTAINER_HOST`, else the `podman system connection list` row named by
  `CONTAINER_CONNECTION` or flagged `Default`) must classify Local. A podman
  machine (`ssh://`), a missing connection, or a rootful podman is UNSAFE.
  Consequence: native Linux podman without the socket service is UNSAFE —
  enable it with `systemctl --user enable --now podman.socket`.
- **docker-outside-of-docker is UNSAFE.** When the runner is itself inside a
  container (`/.dockerenv`, `/run/.containerenv`, or a container marker in
  `/proc/1/cgroup`) the daemon socket is the HOST's: the "isolated" gate
  container would be a sibling on the host daemon and the mounted checkout
  path would be interpreted in the host's filesystem namespace. Every remote
  endpoint is unsafe for the same reason — a bind-mount source is resolved on
  the daemon's host, not the runner's.

**A SAFE verdict does not mean pulls work — and since #4046 the runner no
longer inherits the store that made them hang.** Detection probes (`docker
context show` / `inspect`, `docker version`, `podman info` / `version`) never
pull and invoke no credential helper. The hang they could not see — every pull
stalled on a `docker-credential-desktop get` child while the macOS screen is
LOCKED — came from the operator's interactive `credsStore`, which the docker
CLI consults even for an anonymous public pull. Every post-selection runtime
call is now pinned to a runner-chosen config (§ "Runtime CLI credentials"),
so the default never invokes a helper, and an opt-in config's helpers are
probed under a bound and fail fast as `container_credentials_blocked`.

## The container path (`container.go`)

`ContainerSpec.BuildArgv(MountPolicy)` renders exactly:

```
<docker --host | podman --url> unix://<validated socket>
  run ( --rm --name fishhawk-gate-<hex>
      | --name fishhawk-gate-<hex> --label org.fishhawk.gate-container=1 )
  --network=none --cap-drop=ALL
  --security-opt=no-new-privileges [--memory=<m>] [--cpus=<c>]
  --workdir /work (--user <uid>:<gid> | --userns=keep-id)
  -v <checkout>:/work
  ( -v <gocache>:/gocache -v <gomodcache>:/gomodcache -v <lintcache>:/lintcache
  | -v <gomodcache>:/gomodcache -v fishhawk-gate-cache-<run>-<stage>-<hex>:/gatecache )
  [-v <passwdfile>:/etc/passwd:ro] [-v fishhawk-gate-svc-<hex>:/pgsock:ro]
  -e K=V … -e GIT_CONFIG_COUNT=<n+1> -e GIT_CONFIG_KEY_<n>=safe.directory
  -e GIT_CONFIG_VALUE_<n>=/work --entrypoint '' <image> <argv…>
```

`BuildArgv` is unchanged by the launch marker (#5408, ADR-102 A1): a gate
the runner marks `withLaunchMarker` (only the committed-tree verify) hands it
an `Argv` already wrapped by `WrapLaunchMarker` (`launchmarker.go`), so the
`<argv…>` tail reads `sh -c <marker script> fishhawk-gate-launch <nonce>
<verify argv…>`. Every unmarked exec's argv is byte-unchanged. See
§ "Never-executed gates → category C", `launch_failed`.

The `run` alternatives are `ContainerSpec.RetainOnExit` false (the default:
`--rm`, byte-identical to the pre-#5807 argv) and true (retained after exit and
labelled `GateContainerLabel`, so the runner can read the runtime's own
`State.OOMKilled` before removing it; only a memory-bounded runner sets it, see
§ "OOM attestation (ADR-102 A2)"). `TestBuildArgv_RetainOnExit` pins both.

The first cache alternative is the BIND form (`ContainerSpec.CacheVolume`
empty — byte-identical to the pre-#3967 argv, so every existing golden passes
unedited); the second is the VOLUME form (§ "Persistent cache volume"), whose
`/gatecache` mount is read-write and replaces the `gocache` / `lintcache`
binds.

- **The validated endpoint is BOUND to every invocation.** `DetectRuntime`
  validates the endpoint once, at selection, but the CLI re-resolves its
  endpoint on EVERY invocation from mutable state (`docker context use`,
  `~/.docker/config.json`, `DOCKER_HOST`/`DOCKER_CONTEXT`,
  `CONTAINER_HOST`/`CONTAINER_CONNECTION`, `containers.conf`), so a context
  switch between two gates would otherwise send the next bind-mount request to
  a daemon nobody validated. `Runtime.EndpointArgs` renders the global
  endpoint flag (`docker --host unix://<socket>` / `podman --url
  unix://<socket>`, which overrides both the context store and the
  environment) between the binary and the subcommand of BOTH `BuildArgv` and
  `KillArgv`; `Runtime.BindEndpointEnv(base, dockerConfigDir)` drops the
  four endpoint override variables AND `DOCKER_CONFIG` / `REGISTRY_AUTH_FILE`
  from the CLI's env, re-pins `DOCKER_HOST` / `CONTAINER_HOST` to the same
  socket and pins `DOCKER_CONFIG=<dockerConfigDir>` (plus
  `REGISTRY_AUTH_FILE=<dir>/config.json` for podman, #4046); a `Runtime` with
  no `SocketPath`, or an empty / relative `dockerConfigDir`, renders NOTHING
  (`ErrContainerSpec`). Pinned by `TestBuildArgv_EndpointBindingPrecedesRun`,
  `TestBindEndpointEnv_DropsOverridesAndPins`,
  `TestBindEndpointEnv_RefusesMissingDockerConfig`, the runner-seam
  `TestRunGateInContainer_EndpointBoundAfterSelection` (selection recorded,
  THEN `DOCKER_HOST`/`DOCKER_CONTEXT` redirected, run + rm still bound) and
  the live fixture (l) `TestGateContainer_EndpointBoundAcrossContextSwitch`.

- **The mounts, and nothing else.** The checkout at `/work` (the working
  directory), the three per-exec throwaway caches — or, in the volume form,
  the per-exec module cache plus the runner process's cache volume at
  `/gatecache` — the runner-generated
  `/etc/passwd` (read-only; `PasswdFile`, omitted when the read degraded) and,
  only when a gate service is provisioned, its socket volume at `/pgsock`
  (read-only; `ServiceMounts`). The passwd file is a host bind source and goes
  through `ForbidSocketMounts` with the other four; a service mount is a NAMED
  volume, and `BuildArgv` refuses with NO argv any volume not matching
  `^fishhawk-gate-svc-[0-9a-f]{12}$`, a target that is not absolute, clean and
  non-root, or a mount that is not read-only — so a host path or the daemon
  socket can never ride in as a "volume"
  (`TestBuildArgv_ServiceMountRefusesNonServiceVolume`). The cache volume is
  likewise a NAMED volume: `BuildArgv` refuses with NO argv any
  `CacheVolume` not matching
  `^fishhawk-gate-cache-<uuid>-<uuid>-[0-9a-f]{12}$` (`cacheVolumePattern`;
  no `/`, `.`, `:` or upper case, so it can never name a host path, the
  daemon socket or a second mount field), BEFORE any `-v` token, and the
  checkout, module cache and passwd file still go through
  `ForbidSocketMounts` in volume mode
  (`TestBuildArgv_CacheVolumeRefusesNonCacheVolume`,
  `TestBuildArgv_CacheVolumeStillGuardsCheckout`). No socket, no `/run`,
  no host cache is ever a bind source. These additions are the scoped
  exceptions ADR-063's #2137 and #3967 addenda record.
- **`/work` is a git safe directory (#4390).** Docker Desktop 4.95 presents a
  bind-mount ROOT as uid 0, so git run as the non-root gate user refused
  `/work` with `fatal: detected dubious ownership`, and Go VCS stamping
  (`error obtaining VCS status: exit status 128`) failed every lint typecheck
  in a container verify. `BuildArgv` therefore declares `/work` a
  `safe.directory` through COMMAND-scope config on every exec: it appends
  `GIT_CONFIG_COUNT=<n+1>`, `GIT_CONFIG_KEY_<n>=safe.directory` and
  `GIT_CONFIG_VALUE_<n>=/work` to the rendered env. Command scope is protected
  configuration (git-config(1) SCOPES, the only scope `safe.directory` honours
  besides the system and global files), so the pin survives the
  `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM=/dev/null` pins (#3102). It COMPOSES:
  the entry lands after any `GIT_CONFIG_KEY_n`/`VALUE_n` pairs already in the
  env and never overwrites them (a stale pair at its own index is replaced);
  an existing `GIT_CONFIG_COUNT` that is not a decimal count of the pairs
  present, or that names a pair that is absent, is REFUSED as
  `ErrContainerSpec` with no argv, which `runGateInContainer` maps to
  `gateUnavailable` (category C), never a tree verdict. The value is the exact
  `/work`, deliberately narrower than `scripts/test --in-gate-image`'s `*`.
  `-buildvcs=false` is rejected as the fix: it would hide the symptom for `go
  build` and silently degrade `scripts/test`'s git-dependent legs. Pinned by
  the `BuildArgv` goldens, `TestBuildArgv_PinsGitSafeDirectoryForWork`,
  `TestBuildArgv_GitSafeDirectoryComposesWithExistingCount`,
  `TestBuildArgv_GitSafeDirectoryRefusesMalformedConfig`, the runner-seam
  `TestRunGateInContainer_GitSafeDirectoryPinned` and the live fixture (q).
- **`--entrypoint ''` precedes the image and the full argv follows it**
  (approval condition 1 of #2134): an image whose `ENTRYPOINT` is `git`
  (`docker.io/alpine/git`, the pinned e2e image) cannot swallow or reinterpret
  the gate command. Pinned by the `BuildArgv` golden and by the live
  `TestGateContainer_EntrypointResetSmoke`.
- **Rootless podman gets `--userns=keep-id`; everything else `--user uid:gid`**
  so bind-mount writes are owned by the runner user on Linux
  (`TestGateContainer_LinuxOwnership`).
- **`KillArgv` = `<runtime> (--host|--url) unix://<socket> rm -f <name>`.**
  Killing the runtime CLI does not stop the container, so the runner runs this
  on a detached, bounded context whenever the exec returned -1
  (`TestGateContainer_TimeoutKillsContainer` goes red without it), under the
  same endpoint binding as the run — cleanup reaches the daemon that ran the
  container and no other.

**The resolved-path socket-mount guard.** `ForbidSocketMounts(policy, sources…)`
runs over every source BEFORE any `-v` token is emitted and returns the refusal
with NO argv. Each source must be absolute; it is `EvalSymlinks`-resolved so an
innocuously named symlink cannot dodge the checks; it is refused when the
resolved path lies under `/run` or `/var/run` (both sides resolved, compared by
PATH COMPONENT — macOS `/var/run` → `/private/var/run` is caught, `/runway` is
not), when a symlinked source resolves outside `MountPolicy.Permitted` (the
checkout, the visible-cache root and the lint-cache dir), when it is itself a
socket, when it equals or contains `MountPolicy.DaemonSocket` (the detected
`Runtime.SocketPath`), or when a `WalkDir` bounded to `MaxDepth` finds a socket
(a symlink entry is `Stat`'d for a socket target but never descended into).

**Documented residual (test-pinned, approval condition 6 of #2134): the walk is
bounded to depth 8** (`DefaultMaxMountDepth`). A socket deeper than that is NOT
detected — `TestForbidSocketMounts_DepthBound` pins the limit as a limit, not a
control. The cost is one sub-second walk of the checkout per container exec.
Do not widen or remove the bound silently.

**The container env rung.** `ContainerEnv(sanitized, extras)` projects the
runner's already-sanitized gate env (`sanitizedGateEnv`, ADR-029) into the
container: only `TZ`/`LANG`/`TERM`, `LC_*`, `CGO_*` and an explicit Go
tuning-name set (`containerEnvAllowGo`, NOT a bare `GO*` prefix, #4048) survive,
then `HOME=/tmp`, `GOPATH=/tmp/gopath`, `GOCACHE=/gocache`, `GOMODCACHE=/gomodcache`,
`GOLANGCI_LINT_CACHE=/lintcache`, `GOPROXY=off`, `GOTOOLCHAIN=local`,
`GIT_CONFIG_GLOBAL/SYSTEM=/dev/null` and `FISHHAWK_GATE_CONTAINER=1`
(`GateContainerMarker`, on EVERY container exec) are appended drop-then-append,
then the runner's `extraEnv` entries drop-then-append so a caller-supplied value
wins. The LAST extra is always the runner's own `FISHHAWK_TEST_OVERLAP=<0|1>`
pin (#5819), appended by `runBoundedGateArgvDisposed` after the caller's
extras, so it beats a caller-supplied value; the allow-list itself still
denies every `FISHHAWK_TEST_*` key in the sanitized env
(`TestContainerEnv_FishhawkTestKeysDenied`,
`TestRunGateInContainer_TestOverlapPin`). `runGateInContainer` then applies `WithGateImageEnv`, which pins
`FISHHAWK_GATE_IMAGE_REF=<the resolved image>` (`GateImageRefEnvKey`: the
`FISHHAWK_GATE_IMAGE` tag, a declared `gate_container`'s `name@digest`, or a
`fishhawk-gate-build` tag) drop-then-append AFTER the extras, so the runner's
value wins ([#5453](https://github.com/kuhlman-labs/fishhawk/issues/5453):
`scripts/test lint` names it in its `gate_image_stale` line). It is
runner-set and bypasses the allow-list by design, like the pins above; it
carries no secret, only an image reference, never a registry URL with userinfo.
It is deliberately NOT `FISHHAWK_GATE_IMAGE`, the runner's own configuration
variable, which never crosses into the container
(`TestWithGateImageEnv`, `TestRunGateInContainer_GateImageEnv`). In the volume form `WithCacheVolumeEnv` then re-pins
`GOCACHE=/gatecache/gocache` and `GOLANGCI_LINT_CACHE=/gatecache/lintcache`
drop-then-append (the bind-form `/gocache` / `/lintcache` are not mounted
there). A provisioned service's env (`PostgresService.GateEnv`, the
`FISHHAWK_TEST_PG_URL` pin) is applied after ALL of that by `WithServiceEnv`,
so neither the sanitized env nor extras can redirect the DSN
(`TestContainerEnv_ServiceEnvWinsOverExtras`). None of these functions emits a
`GIT_CONFIG_COUNT`/`KEY_n`/`VALUE_n` entry: `ContainerSpec.BuildArgv` composes
the `/work` `safe.directory` pin onto whatever env it is handed, last (§ "The
container path", **`/work` is a git safe directory**).
The RUNNER's own inherited environment goes to the runtime CLI (it needs
`PATH`) with the endpoint and the config BOUND (`BindEndpointEnv`:
`DOCKER_HOST` / `DOCKER_CONTEXT` / `CONTAINER_HOST` / `CONTAINER_CONNECTION` /
`DOCKER_CONFIG` / `REGISTRY_AUTH_FILE` dropped, the validated socket and the
runner-chosen docker config re-pinned); the sanitized env crosses into the
container via `-e` only (`TestGateContainer_EnvAllowList`).

**Which Go variables cross (#4048).** The container's toolchain, `GOROOT` and
`GOOS`/`GOARCH` are baked into the image, so a host Go variable naming the HOST
toolchain or platform must not reach it: a toolchain-switching host exports a
darwin `GOROOT` to the runner process, and the old bare `GO*` prefix forwarded
it as `-e GOROOT=…darwin-arm64`, which broke every in-container `go`. The
HOST-side gate path (`sanitizedGateEnv` / `gateEnvAllowGo`, and the host-side
module seed, which needs the host toolchain) is untouched; only the projection
into the container narrowed.

| Variable | Container sees | Why |
|---|---|---|
| `GODEBUG`, `GOEXPERIMENT`, `GOFIPS140`, `GO111MODULE`, `GOGC`, `GOMEMLIMIT`, `GOTRACEBACK` | the inherited value, verbatim | platform-independent tuning |
| `GOMAXPROCS` | unbounded gate: the inherited value, verbatim (an extra wins). CPU-bounded gate (#5663): `min(inherited or extra value, ceil(C))`, pinned after extras and the image ref | platform-independent tuning; a bounded gate's default is sized to its CPU quota (§ "Resource bounds (#5663)") |
| `GOFLAGS` | the inherited value after `containerGoflags` | see the rules below |
| `HOME`, `GOPATH`, `GOCACHE`, `GOMODCACHE`, `GOLANGCI_LINT_CACHE`, `GOPROXY`, `GOTOOLCHAIN` | the runner pin, whatever was inherited | cache and toolchain pins (drop-then-append) |
| `GOROOT`, `GOTOOLDIR`, `GOBIN`, `GOENV`, `GOWORK`, `GOMOD`, `GOCACHEPROG`, `GOCOVERDIR`, `GOTMPDIR`, `GOAUTH` | absent | name host paths or host-only programs that do not exist in the container |
| `GOOS`, `GOARCH`, `GOHOSTOS`, `GOHOSTARCH`, `GOEXE`, `GOGCCFLAGS`, `GOVERSION` | absent | describe the HOST platform/toolchain; `GOOS`/`GOARCH` would silently cross-compile |
| `GOOGLE_*` | absent | not Go variables; the old prefix admitted them |
| `CGO_*` | the inherited value, verbatim | **residual, not fixed (#4048):** the prefix still crosses, and `CGO_CFLAGS`/`CGO_LDFLAGS` can carry host paths (e.g. `-I/opt/homebrew/include`). Harmless for the race detector's own cgo use, but could affect a module with its own cgo code |

`containerGoflags` (applied to the inherited `GOFLAGS` only; runner `extraEnv`
is not filtered): (1) a value containing a quote character is dropped whole
(fail closed), because Go splits `GOFLAGS` with a quote-aware splitter, so a
quoted field could hide a host path from a whitespace split; (2) otherwise each
whitespace-separated `-name=value` / `--name=value` field whose value starts
with `/` is dropped (`-modfile`, `-overlay`, `-pgo`, `-pkgdir`, `-toolexec`, …:
an absolute path names a host file; a container-absolute value is dropped too,
which loses only tuning), while relative values and bare flags are kept; (3) if
nothing survives the key is omitted rather than emitted as `GOFLAGS=`. Pinned
by `TestContainerEnv_HostGoVarsNeverCross`, `TestContainerGoflags`,
`TestContainerEnv_GoflagsSanitizedInProjection` and the cross-boundary
`TestRunGateInContainer_HostGoEnvNeverReachesContainer` in
`cmd/fishhawk-runner`. Because the host `GOROOT` no longer crosses, AGENTS.md's
`go env -w GOTOOLCHAIN=go1.25.6` remedy is safe on a host that also runs the
container path.

### Resource bounds (#5663)

Opt-in (`resources.go`, E114.9). With `FISHHAWK_GATE_MEMORY` and
`FISHHAWK_GATE_CPUS` unset or empty, `ContainerSpec.Resources` and
`PostgresService.Resources` are zero and every argv and the container env are
byte-identical to an unbounded runner: the unedited `TestBuildArgv_Golden`,
`TestBuildArgv_CacheVolumeGolden` and `TestPostgresServiceArgv_Golden` pin it.

When set, the bound renders as `[--memory=<m>] [--cpus=<c>]` right after
`--security-opt=no-new-privileges` on the gate container's `run`, on its
work-tree preflight (a copy of the same spec) and on the Postgres service's
`run -d` (ADR-088 invariant 2's runner ceiling). Each container is bounded
independently, so one exec's worst case is the SUM of the gate's and the
service's bounds. `BuildArgv` and the service argv refuse a malformed or
non-normalized hand-built `Resources` (`ErrContainerSpec`) with no argv.

The [verify command environment](../../../docs/spec/workflow-v2.md#verify-command-environment)
defines the repository-facing contract for `FISHHAWK_TEST_P` and `FISHHAWK_TEST_OVERLAP`.

**The cgroup flags are the control.** A CPU bound also pins two DEFAULTS into
the gate container's env (`Resources.GateEnv`, applied by `WithResourceEnv`):

| `FISHHAWK_GATE_CPUS` (C) | `GOMAXPROCS` = ceil(C) | `FISHHAWK_TEST_P` = min(4, max(1, floor(C/2))) |
|---|---|---|
| 0.25 / 1 | 1 | 1 |
| 1.5 / 2 | 2 | 1 |
| 4 | 4 | 2 |
| 6 | 6 | 3 |
| 8 / 14 | 8 / 14 | 4 |

`scripts/test` reads `FISHHAWK_TEST_P` as `go test -p` (default 4,
`DefaultTestParallelism` mirrors it), so the derived value only ever LOWERS the
default. Precedence: after `ContainerEnv`'s extras and the image ref, before the
cache-volume env and the service env (which never touch these keys). An
inherited or extra value ABOVE the derived one is lowered; one BELOW it is kept
(the bound never raises an operator's own setting); a malformed or non-positive
one takes the derived value. A memory-only bound derives nothing. These pins are
defaults, not enforcement: code inside the gate can override them.

**Sizing.** The 2026-10-08 canary's container verify peaked at about 4.2 GiB and
about 12 cores at `-p 4`: about 1 GiB and 3 cores per concurrent test binary.
That is the sequential loop, the runner's default (`DefaultTestOverlap` `0`).
With the module lanes on (the operator's `FISHHAWK_TEST_OVERLAP=1` opt-in,
#5819) `scripts/test` runs backend at `-p FISHHAWK_TEST_P` beside one `-p 1`
lane of the other modules, so the peak is TEST_P + 1 binaries, not TEST_P. The
first overlapped gate on the development host measured a whole-container
`scripts/test: cgroup-memory-peak` of about 10.3 GiB (10788512 KiB) at
TEST_P + 1, page cache possibly included: about double the per-binary
estimate, so size an opted-in gate's memory to that measurement. At C = 4 or 5
(TEST_P 2) the lane's binary is +50% over the per-binary CPU sizing, at C = 6
or 7 +33% and at C >= 8 +25%: expect CFS throttling and possible timing
flakes. The TEST_P + 1 bound is an operator decision (the C11 operator with
the fleet coordinator), and so is the runner's sequential default: the first
overlapped gate also hit a wall-clock flake. Below C = 4 TEST_P is 1 and the
loop is sequential by design, so a gain needs C >= 4; removing the opt-in (or
`FISHHAWK_TEST_OVERLAP=0`) restores the sequential loop. `FISHHAWK_GATE_MEMORY` bounds the Postgres service
too, and its RAM-backed PGDATA tmpfs is charged to that bound, so the value must
also hold every database the suite creates (`pgtest` clones a migrated template
per test). A service OOM that the runtime ATTESTS (the service container's own
`State.OOMKilled`) is no verdict, category C naming `FISHHAWK_GATE_MEMORY`
(§ "OOM attestation (ADR-102 A2)"); a service child OOM the runtime does not
report still surfaces as failing tests (a dropped connection). Neither is a
provisioning failure. **Deadline risk (unmeasured).** A CPU bound slows the
gate, while `scripts/test` gives each test binary the 20m `-timeout` default (the
gate always uses it) and the implement stage's `verify.timeout` is 55m. The
slowdown is UNMEASURED: time one bounded full verify before relying on a bound.
Low CPU values may push the runner package past 20m.

Residuals:

- **Only a runtime-ATTESTED OOM kill is no verdict.** A memory bound tighter
  than the suite needs makes the kernel kill a process in the gate (or service)
  container. When the runtime's own `State.OOMKilled` reads `true` after a
  launched, non-timed-out, non-zero exit, the gate is `gateOOMKilled`: no
  verdict, category C (the merge-candidate pass reports `not_executed` /
  `verify_gate_oom_killed`), never the fix agent, with a reason naming
  `FISHHAWK_GATE_MEMORY` (§ "OOM attestation (ADR-102 A2)"). Everything else
  stays classified as before (A2.3, A2.5): no attestation, a `false`, failed or
  unparsable read, exit 137 or `signal: killed` text alone, or a runtime that
  does not report a child or service OOM. Such a kill still reads as an
  executed red tree.
- **`--memory-swap` is unset**, so the runtime lets a container use swap equal to
  `--memory` when the host has swap.
- **A `--cpus` value above the container VM's CPUs** (Docker Desktop's VM can
  have fewer than the runner host, which is what the startup check compares
  against) is refused by the runtime at `run`. The committed-tree verify then
  fails at the work-tree preflight (`gateUnavailable`, category C). An exec
  with a gate service fails at the service `run -d` (also `gateUnavailable`).
  Only an unmarked exec with no gate service sees the runtime's exit 125
  output as its result. Size the bound at or below the VM's CPUs.
- **Helper containers are unbounded:** the passwd read, the cache-volume
  prepare and check helpers, and the service readiness/bootstrap `exec`s.
- **An in-repo `gate_container` image BUILD is not bounded:** its `RUN` steps
  run under the build, which these flags do not reach.

### OOM attestation (ADR-102 A2)

`oom.go`, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807). This
is the implementation of ADR-102 Amendment A2: a runtime-attested OOM kill in a
memory-bounded gate container is not a verdict.

- **A2.1 (bounded only, out of band).** With `FISHHAWK_GATE_MEMORY` set, the
  runner's `runGateInContainer` sets `RetainOnExit`, so the gate container is
  retained after exit and the runner removes it with `rm -f` (`KillArgv`). A
  removal failure logs `gate_container_remove_failed`, naming the container and
  the label, and never changes the verdict. The work-tree preflight keeps
  `--rm`. After a LAUNCHED exit (a marked exec needs its launch marker), not
  killed by the runner's deadline and NON-ZERO, the runner runs
  `OOMKilledInspectArgv` (`<bin> <endpoint…> container inspect --format
  {{.State.OOMKilled}} <name>`, which refuses any name that is not a gate or
  gate-service name). It inspects the gate container and, when provisioned,
  the Postgres service container before its teardown, each bounded to 30s.
  `ParseOOMKilled` reads the LAST non-empty line and accepts exactly `true` or
  `false`, which tolerates a leading CLI warning. Any `true` makes the exec
  `gateOOMKilled` and logs `gate_container_oom_killed`. The output then ends
  with a runner-authored trailer naming the killed container(s) and
  `FISHHAWK_GATE_MEMORY=<value>`.
- **A2.2 (no verdict, no in-place re-run).** `gateOOMKilled` takes precedence
  over exit 75 / 73. It routes to category C, never the fix agent, and is
  declared `no_verdict=oom_killed` on the committed-tree `verify_run`.
- **A2.3 (fail-open to today's reading).** Exit 0 is never inspected. A
  `false`, failed or unparsable read logs `gate_container_oom_inspect_failed`
  (the latter two) and keeps today's classification. Exit 137 or `signal:
  killed` text alone is never read as an OOM kill.
- **A2.4 (unbounded unchanged).** An unbounded runner keeps the byte-identical
  `run --rm` argv and makes no extra runtime call.
- **A2.5 (accepted detection gap).** A runtime that does not report a child or
  service OOM leaves the exec classified as before, never a wrong C.
- **A2.6.** The verify sites that consume the disposition own their own
  precedence rules (runner/README.md).
- **A3 (unmarked execs, ADR-102 Amendment A3).** The diff-coverage,
  counterfactual, fan-in and crosscheck execs carry no launch marker, so any
  non-timed-out non-zero exit is inspected. The attestation is read before the
  exec's output: diff coverage is `not_measured`; a counterfactual run or its
  control-built `go list` is `error` / `test_command_failed`; a fan-in package
  or crosscheck `go_test` probe is `error` / `gate_oom_killed`, so the job is
  `inconclusive` even when real FAIL lines coincide (follow-up #5906). Never a
  pass.

A runner SIGKILLed between the gate's exit and the removal leaves one EXITED,
labelled container. docs/deploy/self-hosted.md carries the cleanup command,
which filters `status=exited` and uses plain `rm`. Pinned by
`TestOOMKilledInspectArgv`, `TestParseOOMKilled`,
`TestRunGateInContainer_OOMKilled` and the live fixture (t). The live
fixture skips on the A2.5 residual (exit 137 with the runtime answering
`false`); its decision is pinned hermetically by
`TestGateContainer_OOMAttestationResidual` (#5969).

## Runtime CLI credentials (`dockerconfig.go`, E51.26 / [#4046](https://github.com/kuhlman-labs/fishhawk/issues/4046))

**Cause.** The docker CLI resolves credentials for EVERY registry it talks
to, an anonymous public pull included, through the config's `credsStore` /
`credHelpers`. Docker Desktop's `desktop` helper reads the macOS keychain, and
while the screen is locked `docker-credential-desktop get` blocks, so every
pull the runner made under the operator's inherited `DOCKER_CONFIG` hung
until its step bound. The runner therefore never runs a post-selection
runtime call under the operator's interactive config.

**The posture is fixed at startup** (`Credentials`, recorded on the
`gate_isolation_configured` line and stamped on a container-path
`Selection.Credentials`):

- `anonymous` (default, `FISHHAWK_GATE_DOCKER_CONFIG` unset) — a RUNNER-OWNED
  config (`NewAnonymousDockerConfig`): a temp dir (mode `0700`) whose
  `config.json` (mode `0600`) holds ONLY `{"auths":{"fishhawk.invalid":{}}}`
  plus `cliPluginsExtraDirs`, with NO `credsStore` and NO `credHelpers`. The
  one auths entry is a credential-free PLACEHOLDER (an empty object, no
  `auth` / `identitytoken`, keyed by an RFC 2606 reserved name no image can
  name) and is load-bearing: with an EMPTY auths map the docker CLI's
  `LoadDefaultConfigFile` sees `ContainsAuth()` false, runs
  `credentials.DetectDefaultStore`, and adopts the platform default helper
  (`docker-credential-osxkeychain` on darwin, `-pass` or `-secretservice` on
  linux) whenever it is on `PATH`, consulting it even for an anonymous public
  pull — the same locked-screen hang (#4046 review; operator-reproduced on
  Docker 29.5.3). One entry makes `ContainsAuth()` true, so detection is
  skipped and every registry resolves through the plain file store, which
  holds nothing for it. Minted
  lazily on the first container exec of a runner process
  (`gateDockerConfig`), reused by every later exec, and removed at
  `cleanup()` AFTER the cache volumes (whose `volume rm` still runs under it).
  The plugin dirs are carried forward so `docker buildx` still resolves
  (Docker Desktop installs it under `~/.docker/cli-plugins`, which a
  repointed `DOCKER_CONFIG` would otherwise hide): `OperatorPluginDirs` reads
  exactly ONE file — the inherited `DOCKER_CONFIG`'s `config.json`, else
  `$HOME/.docker/config.json` — read-only, decoding ONLY its
  `cliPluginsExtraDirs` key (absolute entries only), and always prepends that
  dir's `cli-plugins`. An absent or malformed file still mints the anonymous
  config, with just the `cli-plugins` dir. The operator's interactive config
  is never used for credentials (it is read for that one key, never for
  `auths` / `credsStore` / `credHelpers`).
- `operator_config` (`FISHHAWK_GATE_DOCKER_CONFIG=<dir>`) — an
  operator-prepared config, validated at startup
  (`LoadOperatorDockerConfig`) and NEVER removed (`DockerConfig.Remove` is a
  no-op for a dir the runner did not mint). This is how a private gate,
  service or build-base image is pulled.

**The every-call guarantee** covers every runtime call AFTER selection — the
declared pull and inspect, the build, the passwd read, the cache volume
steps, the gate service lifecycle, the gate `run`, its `rm -f` kill and the
cleanup removals — because all of them run under the ONE bound env
`runGateInContainer` builds (`BindEndpointEnv`), which refuses to bind
without a config dir. Pinned by
`TestRunGateInContainer_EveryRuntimeCallPinsRunnerDockerConfig` and
`TestDeclaredImage_PullUsesRunnerDockerConfigNotInherited`.

**The credential probe (opt-in config only).** Before any runtime call that
could pull, the runner probes every (helper, server) pair the operator config
would invoke for an image THIS exec pulls — `DockerConfig.ProbesFor`
mirrors the CLI's choice: `credHelpers[server]` when the key exists (an empty
value is the plain file store), else `credsStore`; Docker Hub's key is
`https://index.docker.io/v1/`, every other registry's its host. A pair no
image matches is NEVER run (an ECR `credHelpers` entry while the gate image
lives on Docker Hub). Probe site (a) is `runGateInContainer` before the
resolution / passwd / cache / service steps: the gate image by reference plus
the Postgres service image. Probe site (b) is `resolveBuiltImage` after the
content-addressed inspect MISS and before the build: every Dockerfile base.
`ProbeCredentialHelper` resolves `docker-credential-<name>` on the bound
env's `PATH`, runs `get` with the server on stdin and stdout / stderr on the
null device (an answer is a credential and is never read), in its OWN process
group with a `Cancel` that SIGKILLs the whole group and a `WaitDelay`; a
helper that has not answered within 20s (`gateCredentialProbeTimeout`) is
`blocked` and fails the exec `gateUnavailable` (category C) with
`container_credentials_blocked: credential helper docker-credential-<name> did
not answer within <bound> for <server> (a locked keychain/screen, or a slow
network-backed helper)`. A probe whose CALLER's context ended first (the
stage aborting) is `cancelled`, never `blocked` — it also fails the exec
`gateUnavailable`, naming the cancellation instead of a lock that did not
occur. A missing helper is logged and left to the pull's own error. Site (b)
re-parses the committed Dockerfile for its bases; a parse error there (which
`ScreenDockerfile` on the same bytes makes unreachable today) fails the exec
`gateUnavailable` rather than skipping the probe into the build. Every probe logs one `gate_credentials_probe` line (site, helper,
server, outcome — never output). Probes run on EVERY exec, uncached.

**Residuals (named, not closed).**

- *Podman.* `REGISTRY_AUTH_FILE` scopes podman's auth FILE, but podman can
  still invoke a helper configured in `registries.conf`
  `credential-helpers` — a SYSTEM setting outside `REGISTRY_AUTH_FILE` the
  runner does not rewrite. The default is credential-free for docker and only
  `REGISTRY_AUTH_FILE`-scoped for podman (covered by the unit row only; no
  live podman walk).
- *Runtime detection runs before the seam.* `DetectRuntime` (`docker context
  show` / `inspect`, `version`; `podman info` / `version`) runs at selection
  with the INHERITED env, before any config is pinned. It invokes no
  credential helper — the live fixture (p) runs it under the blocking config
  and asserts the helper was never called — but it is outside the every-call
  guarantee, which covers post-selection runtime calls only. Fixture (p)
  pins `DOCKER_HOST` to the socket its runtime already validated and clears
  `DOCKER_CONTEXT`, because the blocking config holds no context metadata:
  without the pin the default context resolves `/var/run/docker.sock`, absent
  on a context-based Docker Desktop install. It also puts a logging fake of
  the platform default helper first on `PATH` and asserts zero calls — the
  live control on the placeholder auths entry.
- *Opt-in probe cost.* One outbound credential call per MATCHED pair per
  exec, plus one per build-base pair before a build, with no success caching;
  for a network-backed helper (ecr-login, gcr, acr) that is a live token
  exchange. A slow-but-live helper over the bound is classified blocked (the
  message names both causes). Matching is by image REFERENCE, not local
  presence, so a locally present image is still probed.
- *A lock that begins after the probe.* A screen lock that starts mid-pull
  under an opt-in config still hangs that pull until its step bound. The
  anonymous default never invokes a helper, so it has no such window.

## The throwaway clone (`clone.go`)

`MaterializeClone(ctx, git, repoDir, headSHA, dest)` is the ONE materializer
both runner gate sites (the committed-tree verify gate and `diff_coverage`)
call through `materializeGateCheckout`, on EVERY path including the fallbacks:

1. `git clone --quiet --no-hardlinks --no-checkout <repoDir> <dest>` — a copy,
   never hardlinked objects, never a linked worktree of the primary (`repoDir`
   may itself be a linked worktree; git resolves its `.git` file);
2. best-effort `git fetch origin +refs/remotes/origin/*:refs/remotes/origin/*`
   so the clone carries the source's `origin/*` refs (a local clone maps
   `refs/heads/*` to `refs/remotes/origin/*` but does not copy the source's own
   `refs/remotes`, and the verify gate's diff-base ladder resolves
   `origin/main` first) — reported in `CloneReport`, not fatal;
3. `git rev-parse --verify <sha>^{commit}` must succeed (`ErrCommitNotFound`);
4. `git checkout --quiet --detach <sha>`;
5. `git config --unset remote.origin.url` so nothing in the clone can push or
   fetch back to the primary by its default remote.

WHY a clone and not the `git worktree add --detach` it replaced: a linked
worktree shares the primary's refs, objects and hooks, so a gate that ran
`git update-ref` or wrote a hook planted it in the operator's repository.
`TestGateClone_PlantedRefNeverReachesPrimary` proves both halves — the clone
keeps the plant, and a sibling `git worktree add --detach` checkout DOES leak it
to the primary. Because the clone has its OWN git common dir, `scripts/test
verify`'s lock would key there and contend with nothing (#2645 would reopen);
the runner therefore injects `FISHHAWK_VERIFY_LOCK_PATH` naming the PRIMARY's
`fishhawk-verify.lock` on every host path (`verifyLockPathEnv`), and leaves it
out on the container path, where the primary's filesystem is unreachable
(`TestGateContainer_PrimaryGitUnreachable` asserts the variable is absent
inside the container). Shell half: `scripts/README.md`.

## The Linux no-network sandbox (`sandbox.go`)

`ProbeSandbox` reports available only on Linux with `unshare` and `ip` on PATH
and a passing `unshare -rn -- sh -c 'ip link set lo up && true'` (unprivileged
user namespaces may be disabled — Ubuntu 24.04 AppArmor, Docker seccomp — so
availability is PROBED, never assumed). `WrapSandbox(argv)` returns
`unshare -rn -- sh -c 'ip link set lo up && exec "$0" "$@"' argv…` with no argv
interpolation. **macOS gap:** there is no unprivileged no-network sandbox on
macOS, so a macOS host reports unavailable with the ADR-063 gap reason and
`auto` selects `clone`; the container path (configure `FISHHAWK_GATE_IMAGE`)
is the way to get network isolation there. **Linux clone-not-sandbox note:**
the netns hides the HOST loopback too, so a gate that needs a daemon on the
host (this repo's testcontainers Postgres) fails under `clone-sandbox`. The
#2137 gate service provisions Postgres on the CONTAINER path only — the
sandbox path has no service — so such a host either runs the container path
(`FISHHAWK_GATE_IMAGE` + `FISHHAWK_GATE_SERVICES=postgres`) or sets
`FISHHAWK_GATE_ISOLATION=clone`. **Residual: IP-layer isolation only.**
`unshare -rn` creates user and network namespaces and no mount namespace, so a
pathname unix socket the runner's user can read (the runtime's own
`docker.sock` / `podman.socket`, an ssh-agent socket) stays reachable from the
sandbox; a gate command that reaches a daemon could start a networked
container. The container path is the isolation that withholds those paths.

## Build-cache posture (`cache.go`) — the INVARIANT

**The host `GOMODCACHE` is the trusted seed and is NEVER bind-mounted into a
container.** The invariant is scoped to the MODULE cache; `GOCACHE` and the
lint cache are never host-seeded or mounted from a host cache either, and
take one of the two postures below. Every container exec gets a fresh EMPTY set of visible cache
directories (`NewVisibleCaches`: `fishhawk-gatecache-*` under the OS temp dir,
0700, empty `gocache` + `gomodcache`), populated HOST-side, mounted for that
one exec, and removed afterwards. The one exception is the slice gate's reach
exec (#5524, `withSeedHandoff` in `gateisolation.go`): once its seed
succeeds, whatever the exec's outcome, its seeded set is handed to the next container exec on the same
clone, the deciding verify, which mounts it WITHOUT seeding and removes it
afterwards. A handoff left for another dir is removed unused, and
`cleanup()` removes any leftover (`TestRunGateInContainer_SeedHandoff`). Host
seeding never opens a directory a container has been given.

- `SeedModCache(ctx, run, checkout, hostModCache, dest, baseEnv, timeout)`
  (1) REFUSES with `ErrDestinationNotEmpty` when `dest.GoModCache` already has
  entries — the invariant's control, so a destination a container has touched
  is never re-seeded (`VisibleCaches.ResetGoModCache` empties the directory
  IN PLACE, symlink-safe, so the runner's seed re-run (#5810) can satisfy this
  control after a failed attempt; it runs only before the container is given
  the caches, and the control itself is unchanged); (2) skips when the checkout has no `go.mod`/`go.work` or
  no `go` binary; (3) REFUSES with `ErrSeedCheckout`, BEFORE any go process
  runs, when the checkout's module metadata would let the host-side seed read
  or write outside the checkout — `go.mod` / `go.sum` / `go.work` /
  `go.work.sum` that is a symlink or not a regular file (at the root, in every
  `go.work` `use` directory and in every directory `replace` target, whose
  own `go.mod` go reads), a `go.work` `use` directory or a directory `replace`
  target (in `go.work` or in any workspace module's `go.mod`) resolving
  outside the `EvalSymlinks`-resolved checkout, or a metadata file that does
  not parse. The metadata-type half of (3) is exported as
  `RequireRegularModuleMetadata(dir)`, a delegate to the same Lstat predicate,
  whose second consumer is the runner's slice-gate host reach load (#5498,
  `runner/cmd/fishhawk-runner/slicereach.go`). The in-image reach load's
  stdlib-only helper (#5524, `runner/cmd/fishhawk-runner/slicereachhelper/`)
  re-implements the same predicate, because it may import nothing outside the
  standard library; (4) runs `go mod download all` under
  `baseEnv` — the runner passes its SANITIZED gate env (`sanitizedGateEnv`,
  ADR-029), never `os.Environ()`, so no runner credential reaches the go
  process — with `GOMODCACHE=dest`, a throwaway `GOCACHE`/`GOPATH` under the
  cache root, `GOFLAGS=-mod=mod -modcacherw`, `GOTOOLCHAIN=local` (an
  untrusted `go`/`toolchain` directive fails the seed by name instead of
  downloading and executing a toolchain), `GOWORK` bound to the checkout's own
  `go.work` or `off` (no parent-directory walk),
  `GIT_CONFIG_GLOBAL/SYSTEM=/dev/null`, `GIT_TERMINAL_PROMPT=0` and
  `GOPROXY=file://<hostModCache>/cache/download,<baseEnv GOPROXY | https://proxy.golang.org,direct>`
  — the host cache is a READ-ONLY proxy source, so every module already on the
  host is copied into the destination and only genuinely new modules reach the
  network (during seeding; the container itself runs `GOPROXY=off`). The
  `go env GOMODCACHE` probe (when `hostModCache` is empty) runs in the cache
  root, NOT in the checkout, under `GOTOOLCHAIN=local` + `GOWORK=off`.
  In `runGateInContainer` the seed runs only AFTER the mount guard has
  accepted every bind source, so a checkout the guard refuses is never handed
  to a host-side go process (`TestRunGateInContainer_MountGuardPrecedesSeed`).
  External-canary fixtures: `TestSeedModCache_RefusesMetadataReachingOutsideCheckout`
  (every hostile-metadata row — thirteen, including a directory `replace`
  target whose `go.mod` links to the canary — refused with the exec seam never
  reached and the host canary untouched), `TestSeedModCache_LiveGoSumSymlinkNeverWrittenThrough`
  (the REAL go: without the guard it reads THROUGH the planted `go.sum` link),
  `TestSeedModCache_EnvIsBaseEnvPlusPinsNeverProcessEnv`, and the runner-seam
  `TestRunGateInContainer_SeedUnderSanitizedEnvRefusesHostileMetadata`.
  **Residual, stated:** `GOTOOLCHAIN=local` means a checkout whose `go.mod`
  requires a newer Go than the runner host has fails the seed with a named
  error rather than auto-downloading — accepted over a toolchain
  download-and-exec driven by untrusted metadata.
- `GOCACHE` has NO seed. Under `FISHHAWK_GATE_CACHE=off` (or a degraded
  cache step) it is the per-exec throwaway `gocache` dir: a cold build cache
  per container exec (a verify that takes a reach handoff reuses the reach
  exec's dir). Otherwise it lives in the runner process's cache volume
  (§ "Persistent cache volume"): cold on the first container exec of the
  process, warm on every later one.
- `VisibleCaches.Remove` is SYMLINK-SAFE (approval condition 2 of #2134): the
  chmod walk examines every entry with Lstat semantics, SKIPS (unlink-only) any
  entry whose mode is `ModeSymlink` — never chmod/chown/open through a link —
  chmods only regular files and directories reached without following a link,
  then `RemoveAll`s. `TestGateContainer_CacheSymlinkNeverReachesHost` plants a
  symlink to a 0444 host file from INSIDE the container and asserts the
  target's mode and contents are untouched, the link is gone with the visible
  dir, and the host module cache carries no planted entry.

**Cost, honestly:** module-cache repopulation on EVERY container exec (three
or more per stage: scoped verify, full verify, diff_coverage, plus fix
iterations and absorbs). A decomposition child's slice gate adds one reach exec
per distinct tree on the container path (#5524). It provisions no gate service
(`withoutGateServices`), and once its seed succeeds it hands its seeded
caches to the deciding verify on the same clone, whatever the exec's outcome
(`withSeedHandoff`), so that tree still pays one seed. Its helper builds in a
fresh per-exec `GOCACHE` (a cold helper compile, about 2s), never the cache
volume. `GOCACHE` and the lint cache are cold on the FIRST
container exec of each runner process and warm afterwards under
`FISHHAWK_GATE_CACHE=process`; under `off` (or a degraded step) they are cold
on every exec, the pre-#3967 cost. Process mode adds a `volume create`, a
prepare helper and a write check before every exec (about two extra
container starts, ~1–2s on Docker Desktop, outside the gate timeout; logged
as `cache_ms`). The container path is opt-in via `FISHHAWK_GATE_IMAGE` (or a
spec-declared `gate_container`), so no default runner pays any of it.
**Residuals:** the fallback paths keep the host caches (they are host exec);
there is no cache shared ACROSS runs or stages (by design, § "Persistent
cache volume"), so the first container exec of every stage is cold; the
per-exec module-cache repopulation is accepted. The first container exec also pulls the image
through the daemon inside the gate timeout — pre-pull it. With
`FISHHAWK_GATE_SERVICES=postgres` every gate container exec also pays a
Postgres start (seconds; OUTSIDE the gate timeout, § "Gate services (#2137)");
the slice gate's reach exec provisions none.

## Persistent cache volume (`cachevolume.go`, E51.18 / [#3967](https://github.com/kuhlman-labs/fishhawk/issues/3967))

Under `FISHHAWK_GATE_CACHE=process` (the default) the container path keeps
`GOCACHE` and the golangci-lint cache in ONE runner-owned NAMED volume per
runner PROCESS instead of per-exec throwaway host dirs. The module cache keeps
its per-exec host-seeded posture unchanged (§ "Build-cache posture").

- **Name, label, mount, env.** `fishhawk-gate-cache-<run uuid>-<stage
  uuid>-<12 hex>` (`NewCacheVolume`: the bound owner ids lower-cased plus 6
  crypto-random bytes; non-UUID ids are an error, so the exec degrades),
  labelled `org.fishhawk.gate-cache=process` (`CacheVolumeLabel`), mounted
  read-write at `/gatecache` (`MountGateCache`), with
  `GOCACHE=/gatecache/gocache` and `GOLANGCI_LINT_CACHE=/gatecache/lintcache`
  (`CacheVolumeEnv` / `WithCacheVolumeEnv`, applied before the service env,
  which stays last). Every builder (`CreateArgv`, `PrepareArgv`, `CheckArgv`,
  `RemoveArgv`) renders NOTHING (`ErrContainerSpec`) for a runtime with no
  validated socket, an unsupported kind, a name off `cacheVolumePattern`, an
  empty or flag-shaped image, or a negative uid/gid
  (`TestCacheVolumeArgv_Refusals`).
- **Lifecycle, per container exec** (`gateCacheVolume` in
  `cmd/fishhawk-runner/gateisolation.go`): mint ONCE per (state, owner) —
  recorded for cleanup BEFORE the create is attempted, so teardown covers a
  partial create — then on EVERY exec, each step through `execGateAuxArgvFn`
  under the bound CLI env and its own bound OUTSIDE the gate timeout:
  `volume create` (1m; idempotent — docker re-uses an existing name, podman
  gets `--ignore`; a volume an operator removed mid-stage is re-created and
  re-owned, never auto-created root-owned by `run -v`), the prepare helper
  (5m, covers a cold image pull) and the write check (1m). Success logs
  `gate_cache_volume_ready {volume, reused}`. `gateIsolationState.cleanup()`
  (deferred by `run()`) removes every minted volume on a fresh bounded
  context: `gate_cache_volume_removed`, or `gate_cache_volume_cleanup_failed`
  naming the label (never a panic; the global is still cleared).
- **Why a prepare helper.** A fresh named volume's root is root-owned, so a
  gate running `--user uid:gid` cannot create its cache dirs in it.
  `PrepareArgv` runs a `--rm --network=none --cap-drop=ALL
  --security-opt=no-new-privileges --entrypoint ''` helper with ONLY the
  volume mounted. **Docker** (and any non-rootless runtime): `--user 0:0`
  with exactly `--cap-add=CHOWN` and `sh -c 'o="$1"; shift; mkdir -p -m 0700
  "$@" && chown "$o" "$@"'`, owner and dirs passed as positional arguments,
  never interpolated. Not `install -d -o -g -m`: busybox `install` chowns
  BEFORE it chmods, and root without CAP_FOWNER cannot chmod a directory it no
  longer owns (EPERM, caught live by fixture (o)). **Rootless podman**
  (#3967 approval condition 1): `--userns=keep-id --user uid:gid`, no
  capability, `install -d -m 0700` — the helper runs AS the caller, so the
  directories are the caller's by construction. **uid-mapping assumption,
  stated:** under rootless `--userns=keep-id` the caller's host uid maps to
  the SAME uid in the container and container root maps to a SUBORDINATE uid
  (never the caller), which is why the podman helper must not run as root;
  the podman argv is golden-pinned but NOT live-validated (no podman host). A
  wrong mapping cannot pass silently: `CheckArgv` then runs, under the SAME
  user pin as the gate exec (`userArgs`), a create-and-remove of a probe file
  in both subdirs, and a failure DEGRADES the exec with
  `gate_cache_volume_unavailable` step `check`, reason `ownership: the gate
  uid U:G cannot write …` — never a misattributed red verify later. Whatever
  a prior gate left in the volume (a symlink included) can only redirect the
  CHOWN-only, network-less helper into the volume or its own throwaway rootfs.
  The prepare and check helpers need `sh`, `mkdir`, `chown` (docker) and
  `install` (podman) IN the gate image: a missing one degrades every exec, and
  the e2e image-contents check (`gateImageBinaries`) names it loudly
  (approval condition 3).
- **DEGRADE, never refuse.** A mint error (non-UUID owner), a render error, a
  non-zero exit or a timeout at `create` / `prepare` / `check` logs
  `gate_cache_volume_unavailable {volume, step, reason}` and that exec runs on
  the per-exec `/gocache` + `/lintcache` binds exactly as under `off`
  (`TestRunGateInContainer_CacheVolumeDegrades`, one row per step and
  failure mode). The gate's disposition is unchanged — a cache step is never
  `gateUnavailable` and never a verdict.
- **Timing.** Every container exec logs one `gate_container_timing` line:
  `cache` (`process` | `degraded` | `off`), `cache_volume`, `cache_ms`,
  `seed_ms`, `service_ms`, `exec_ms`, `exit_code`
  (`TestRunGateInContainer_TimingLogLine`). Provisioning sits outside the gate
  timeout, so `exec_ms` alone is what that timeout bounds.

**The boundary decision: the RUN, via the runner process.** No gate can read a
build cache another run's gate wrote; execs inside one run share it. The name
is crypto-random per process, never derived from shared state, never reused,
and it is removed at process exit. Rejected:

1. *Per-run copy-on-write over a read-mostly shared base.* An overlay mount
   needs CAP_SYS_ADMIN, which `--cap-drop=ALL` removes, and there is no
   trusted writer for the base: every gate is untrusted.
2. *One shared cache relying on content addressing.* Go's build cache maps an
   action id (a hash of the INPUTS) to an output the reader cannot re-verify
   without rebuilding (`cmd/go/internal/cache`: `GetFile` checks only the
   recorded size), and `go test` caches PASS results in `GOCACHE` (`go help
   test`, "Test caching"; `scripts/test` runs `go test -race ./...` without
   `-count=1`). A shared writable cache would let one run plant another run's
   object files AND its test verdict.

**Process-lifetime invariant — an ASSUMPTION the boundary rests on (#3967
approval condition 2).** "One runner process serves exactly one stage of one
run." The spawn model guarantees it: `fishhawk-runner` takes ONE `--run-id`
and ONE `--stage-id` per invocation (`cmd/fishhawk-runner/flags.go`), `run()`
serves that one stage and returns, the host dispatcher spawns a fresh runner
from `bin/` per stage dispatch (a retry or fix-up pass is a new process), and
`run()` installs the gate state, binds its owner once
(`gateState.bindOwner(cfg.runID, cfg.stageID)`, `cmd/fishhawk-runner/main.go`)
and defers `cleanup()`. Because the invariant lives outside this package, a
cheap RUNTIME guard backs it: the name embeds the owning run and stage ids,
and before reusing a minted volume `gateCacheVolume` checks
`CacheVolume.BelongsTo(boundRun, boundStage)`; an exec for a different pair
mints its own (`gate_cache_volume_not_reused`) and never mounts the first's
(`TestCacheVolume_BelongsTo`, `TestGateCacheVolume_DifferentOwnerNeverReuses`,
`TestGateCacheVolume_UnboundStateNeverMountsAnotherOwnersVolume`,
`TestGateCacheVolume_DistinctPerProcessNeverShared`). An unbound or non-UUID
owner (a runner started without `--stage-id`) degrades every exec to the
per-exec caches rather than minting an unscoped volume. A future runner that
serves several stages in one process MUST re-bind the owner per stage.

**Residuals, stated not stronger:**

- **Within-run sharing.** An intermediate fix iteration's test can plant a
  cached PASS result or a crafted compiled object that the full re-verify of
  a LATER SHA in the same stage reads. Backstops: CI's required checks run on
  clean caches before merge, the intermediate commits stay in the PR history,
  and the clone path today exposes the operator's host-wide `GOCACHE` to every
  run — a strictly larger channel. Rollback: `FISHHAWK_GATE_CACHE=off`.
- **The first container exec of every stage is still cold** (there is no
  cross-run base, by the decision above).
- **The module cache is still repopulated per exec** (host-seeded, unchanged).
- **golangci-lint's cache key** hashes package file contents with their paths;
  if a stale lint result could survive a fix iteration inside one stage, `off`
  is the mitigation (the measurement compares exec 2's output to exec 1's).
- **Podman** prepare argv is golden-pinned, not live-validated; a failure
  degrades with `gate_cache_volume_unavailable`.
- **Crash-orphaned volumes.** A runner SIGKILLed mid-stage runs no cleanup.
  With NO runner live: `docker volume rm $(docker volume ls -q --filter
  label=org.fishhawk.gate-cache)` (`podman` takes the same arguments).

**Measurement procedure** (`cmd/fishhawk-runner/gatemeasure_test.go`,
OPT-IN, never counted toward the e2e sentinel). On an idle docker host with
NO live runner (verify lock and the shared test Postgres):

```sh
(cd runner && FISHHAWK_GATE_MEASURE_IMAGE=<digest-pinned fishhawk-gate> \
  go test -run TestGateMeasure_ThreeWayFullVerify -timeout 4h -v ./cmd/fishhawk-runner/)
```

Optional: `FISHHAWK_GATE_MEASURE_COMMAND` (default `scripts/test verify`),
`FISHHAWK_GATE_MEASURE_SHA` (default HEAD), `FISHHAWK_GATE_MEASURE_OUT` (a
markdown file the table is also written to). With the image set and no safe
runtime it FAILS rather than skips. It pre-pulls the gate and Postgres images,
then runs the same SHA's full verify on a FRESH clone per exec through
`runBoundedGateCommandDisposed` on three arms: `clone`
(`FISHHAWK_GATE_ISOLATION=clone`) x2; `container-cold` (container + image +
`FISHHAWK_GATE_SERVICES=postgres` + `FISHHAWK_GATE_CACHE=off`) x1;
`container-volume` (the same with `process`) x2 on ONE state (exec 1 = cold
volume, exec 2 = warm), then cleanup. Wall time per exec; CPU from
`getrusage(RUSAGE_CHILDREN)` on the host arm and the gate container's own
cgroup v2 `cpu.stat` `usage_usec` on the container arms (`n/a` when absent;
neither counts the Postgres container); the cache/seed/service/exec split from
the `gate_container_timing` lines. Every exec must exit 0 with disposition
executed, and every container exec must log exactly one timing line with the
arm's cache posture (a degraded volume arm, or a warm exec on a different
volume, fails the walk) — a red or mis-postured exec invalidates the
comparison. The pure helpers are pinned in-loop by `TestGateMeasureHelpers`.
The walk is ~1.5–2h (five full verifies), beyond an implement budget, so it is
an operator walk. **Recorded: pending operator walk.**

**Decision rule.** Make the container path with `FISHHAWK_GATE_CACHE=process`
this repository's local default when the stage-shaped sequence —
container-volume exec 1 + exec 2 — is within **1.25x** of clone exec 1 +
exec 2 in wall time; otherwise stay clone and pursue the cross-run
trusted-base follow-up. The harness prints the ratio and the verdict.
Interpretation to confirm, not asserted: without `-trimpath` the compile
action id includes the package directory, so the clone arm's per-exec temp
checkout path gets no build-cache hits for this repository's own packages
across execs, while the container always mounts the checkout at `/work`.

**Current decision: the local default is UNCHANGED.** The container path stays
opt-in via `FISHHAWK_GATE_IMAGE` (or a declared `gate_container`) until the
walk records numbers against the rule. `FISHHAWK_GATE_CACHE=process` is the
default only for a runner that has already opted into the container path.

## Gate services (`service.go`, `passwd.go`; ADR-063 #2137 addendum, [E51.4 / #2137](https://github.com/kuhlman-labs/fishhawk/issues/2137))

A daemon-dependent gate command — this repository's pgtest-backed backend
suite — cannot start its own database inside the `--network=none` gate
container (no daemon, no daemon socket, no network). With
`FISHHAWK_GATE_SERVICES=postgres` and the container path selected, the runner
provisions a per-exec Postgres SERVICE container and shares ONLY its unix
socket with the gate. Everything in `service.go` is pure argv/env rendering;
`runner/cmd/fishhawk-runner/gateisolation.go` (`provisionGateService`,
`teardownGateService`) executes it.

**Lifecycle, per container exec** (every argv opens with the endpoint binding
and is rendered — and validated — before any of them runs; a runtime with no
`SocketPath`, a malformed name or a flag-shaped image renders none,
`ErrContainerSpec`):

| Step | Argv (after `<bin> --host/--url unix://<socket>`) | Bound |
|---|---|---|
| volume create | `volume create --label org.fishhawk.gate-service=postgres fishhawk-gate-svc-<12 hex>` | 1m |
| run | `run -d --name <svc> --network=none --cap-drop=ALL --security-opt=no-new-privileges --user postgres --label … --tmpfs /var/lib/postgresql/data -e PGDATA=…/pgdata -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=<random> -e POSTGRES_INITDB_ARGS=--auth-local=scram-sha-256 --auth-host=scram-sha-256 -v <svc>:/var/run/postgresql <image>` — no `-p`, no host path | 5m (covers a cold pull of the service image) |
| readiness | each iteration: `logs <svc>` FIRST; only once it carries `PostgreSQL init process complete; ready for start up.`, `exec <svc> pg_isready -h /var/run/postgresql …`; ready = pg_isready exit 0 AFTER the line | 15s per probe, 90s overall, 250ms interval |
| bootstrap | `exec -e PGPASSWORD=<random> <svc> psql … -c "DO $$BEGIN IF current_setting('server_version_num')::int < 160000 THEN RAISE EXCEPTION 'gate service Postgres must be 16 or newer …'; END IF; END$$" -c "CREATE ROLE fishhawk LOGIN CREATEDB CREATEROLE BYPASSRLS NOSUPERUSER NOREPLICATION PASSWORD 'fishhawk'" -c "CREATE DATABASE fishhawk OWNER fishhawk"` (the version guard runs first, so a pre-16 server creates no role) | 1m |
| gate exec | `BuildArgv` with `-v <svc>:/pgsock:ro` and `FISHHAWK_TEST_PG_URL=postgres://fishhawk:fishhawk@/fishhawk?host=/pgsock&sslmode=disable` applied LAST | the gate's own timeout |
| teardown | `rm -f -v <svc>`, then `volume rm -f <svc>` (one name, two runtime namespaces) | `diffCoverageCleanupTimeout` each, detached context |

- **Least privilege (approval condition 1, widened by #4050).** The gate's
  DSN connects as the role `fishhawk` (`LOGIN CREATEDB CREATEROLE BYPASSRLS
  NOSUPERUSER NOREPLICATION`), never the superuser. initdb's `scram-sha-256`
  local auth means the superuser cannot be reached over the socket without
  its per-service random password, which exists only in the service
  container's env and the host-side runtime argv — never in the gate
  container's env, files, mounts or argv. Why `CREATEROLE` and `BYPASSRLS`
  (#4050): the backend suite assumes the host path's superuser — it seeds
  `FORCE ROW LEVEL SECURITY` tables across accounts (a `NOBYPASSRLS` role,
  owner included, gets `42501 new row violates row-level security policy`)
  and its RLS tests create `NOBYPASSRLS` probe roles. Why that is still
  contained:
  - **`NOSUPERUSER` closes the escape route.** `COPY … TO PROGRAM` and
    server-file access need superuser or membership in
    `pg_execute_server_program` / `pg_read_server_files` /
    `pg_write_server_files`, and the role holds neither.
  - **PostgreSQL 16 bounds `CREATEROLE`, enforced by the version guard.**
    From 16, `CREATEROLE` cannot create or alter a superuser and cannot grant
    a role it holds no `ADMIN` option on, so it cannot reach those
    server-program roles. Before 16 it could, so the bootstrap's first
    statement refuses a server below `server_version_num` 160000 before the
    role exists (`ON_ERROR_STOP` makes that a bootstrap failure: category C,
    the gate never runs).
  - **`BYPASSRLS` affects row visibility only**, inside a throwaway
    `--network=none` database destroyed after the exec. It grants no
    statement the role could not otherwise run.

  Pinned live by `TestPostgresService_LiveLeastPrivilegeOverReadOnlySocket`
  (this package) and fixture (m): from the gate DSN `CREATE ROLE` succeeds
  and an insert into a `FORCE ROW LEVEL SECURITY` table with no policy
  succeeds (the live test), while granting `pg_execute_server_program`
  (`ADMIN option`), `CREATE ROLE … SUPERUSER`, `ALTER ROLE postgres` and
  `COPY … TO PROGRAM` fail with `permission denied`.
  `TestPostgresService_LiveBootstrapRefusesPrePG16` runs the real bootstrap
  against `postgres:15-alpine` (skipping when that image is unavailable) and
  asserts a non-zero exit naming `16 or newer` with no `fishhawk` role
  created. Residual: probe roles the RLS tests create leak on this path,
  since PostgreSQL 16 refuses their creator `DROP OWNED BY`; the cluster is
  per-exec and destroyed after it.
- **No anonymous data volume (approval condition 2).** The image declares a
  `VOLUME` for PGDATA; a `--tmpfs` there means the daemon creates none. The
  service's only mount is the named socket volume, plus the tmpfs; `rm -f -v`
  stays as belt and braces should an overriding image declare another
  `VOLUME`. Fixture (m) inspects exactly one mount (type volume, the
  `fishhawk-gate-svc-` name) and a tmpfs at the PGDATA path.
- **RAM-backed PGDATA (residual).** That tmpfs has no size option, so the
  databases the gate creates (it holds `CREATEDB`) live in memory. By default
  the service container has no memory limit, so they are bounded only by the
  runtime's tmpfs default, and a hostile or simply large suite can pressure the
  runner host's memory. With `FISHHAWK_GATE_MEMORY` set (#5663) the tmpfs is
  charged to the service's `--memory` bound. A service OOM kill the runtime
  attests (`State.OOMKilled` on the service container) is no verdict,
  category C (§ "OOM attestation (ADR-102 A2)"). A PGDATA tmpfs `ENOSPC` that
  kills nothing, or a service child OOM the runtime does not report, still
  surfaces as failing tests, never a provisioning failure
  (§ "Resource bounds (#5663)").
  Host availability only — the service has no egress. Neither container sets a
  pids limit, and the tmpfs still has no size cap of its own.
- **Readiness ordering (approval condition 3).** The image's temporary init
  server answers `pg_isready` before init completes, so the logs are read
  FIRST in every iteration (`PostgresInitComplete`). Pinned by
  `TestRunGateInContainer_ReadinessReadsLogsFirst` and the `ready but
  init-complete line missing` row of `TestRunGateInContainer_ServiceProvisionFailures`.
- **Provisioning never counts against the gate timeout, and never reaches the
  fix agent.** Each step carries its own bound above; ANY failure — a step's
  non-zero exit, the readiness deadline, a parent cancellation (which ends
  the readiness poll at once, also mid-interval) — returns
  `gate container: provision postgres service: <step>: <output>`, `-1`,
  `gateUnavailable` (category C), and the gate argv never executes
  (`TestRunGateInContainer_ServiceProvisionFailures`, one row per mode). A
  readiness failure carries the last `pg_isready` output AND the tail of the
  last service-log read (or that read's own failure), because the teardown
  removes the container and its logs with it.
- **Teardown on every exit.** Registered before `volume create` is attempted,
  so a partial provision, a failed gate and a timed-out gate all tear down
  (`TestRunGateInContainer_ServiceTornDownOnGateFailureAndTimeout`); so does
  a parent cancellation mid-gate or mid-readiness, on a context the
  cancellation does not reach
  (`TestRunGateInContainer_CancelledParentContextStillTearsDown`). A
  teardown failure logs `gate_service_cleanup_failed` (with the label) and
  never changes the verdict
  (`TestRunGateInContainer_TeardownFailureDoesNotChangeVerdict`). Runner log
  lines: `gate_service_provisioned` / `gate_service_removed` (service, volume).
- **Crash-orphaned services.** A runner SIGKILLed mid-exec runs no deferred
  teardown. Both objects carry `org.fishhawk.gate-service`; the label-filtered
  manual cleanup is in `runner/README.md` § "Gate isolation".
- **Image provenance.** `FISHHAWK_GATE_POSTGRES_IMAGE` defaults to the TAG
  `postgres:16.16-alpine`; pin it by digest in any operator environment. An
  override must be PostgreSQL 16 or newer (the bootstrap's version guard).

**Caller passwd entry (`passwd.go`, every container exec, services or not).**
The gate runs as the caller's numeric `uid:gid`, which the gate image's
`/etc/passwd` does not name, so `id -un`, git and libpq's default user fail.
The runner reads the IMAGE's `/etc/passwd` through `PasswdReadArgv` — `run --rm
--network=none --cap-drop=ALL --security-opt=no-new-privileges (--user
uid:gid | --userns=keep-id) --entrypoint '' <image> cat /etc/passwd`,
endpoint-bound, bounded at 5m (a cold gate-image pull) — keeps only its
well-formed entries (`WellFormedPasswd`: seven fields, decimal uid and gid),
because the read's output is the runtime CLI's COMBINED stdout and stderr and
a cold pull's progress lines arrive beside the file with exit 0 (an output
with no entry at all is a failed read;
`TestRunGateInContainer_PasswdReadDropsPullNoise`) — and `BuildPasswd`
appends `<name>:x:<uid>:<gid>:fishhawk gate caller:/tmp:/bin/sh` only when no
entry maps the uid (the name falls back to `fishhawk-gate` unless it matches
`^[A-Za-z0-9._][A-Za-z0-9._-]*$`, so no `:`/newline can forge an entry).
`WritePasswdFile` writes a FRESH `0444` file per exec under the visible-cache
root (approval condition 7); only a SUCCESSFUL read is cached (per image, per
process), so a transient failure is retried on a later exec. A read OR write
failure DEGRADES to no passwd mount with a `gate_passwd_unavailable` log line —
never a refusal (`TestRunGateInContainer_PasswdReadFailureDegrades`,
`TestRunGateInContainer_PasswdWriteFailureDegrades`).

**In-gate test contract (`backend/`).** `pgtest` uses `FISHHAWK_TEST_PG_URL`
as its shared base without testcontainers and Fatalf's — never Skips — on any
failure there; with `FISHHAWK_GATE_CONTAINER=1` and no URL it Fatalf's naming
`FISHHAWK_GATE_SERVICES`. `backend/internal/postgres`'s raw-database helper
creates `fh_raw_<uuid>` databases on that server; the RustFS `tracestore` S3
suite skips inside the gate container. `pgtest`'s own tests take their server
from the same routing (`sharedBaseURL`), so the package is clean in there: `go
test ./internal/pgtest/ ./internal/postgres/` was recorded green inside
`fishhawk-gate:smoke-92445ead` against a provided server on the #2137 fix-up
pass (no daemon socket; NOT the runner-provisioned service, so not the walk).
`directory/internal/store` (a separate module that cannot import `pgtest`)
honours the same routing (#4047): `FISHHAWK_TEST_PG_URL` is its base with
throwaway `fh_dir_<hex>` databases and no testcontainers call, and with
`FISHHAWK_GATE_CONTAINER=1` and no URL it Fatalf's naming
`FISHHAWK_GATE_SERVICES` instead of skipping. Its provided-server path was run
against a hand-started server as the runner's least-privilege role, not
against the runner-provisioned service, so the operator walk below remains
the first run on the real socket.

**Activated (#4040, 2026-10-07).** The walk below went green on 2026-10-06:
a full container-path `scripts/test verify` passed with 166 packages ok, zero
SKIP, in 9m35s. This repository's runners now carry
`FISHHAWK_GATE_IMAGE=fishhawk-gate:local` with `FISHHAWK_GATE_SERVICES=postgres`
on the env path. Set both in the spawning process's environment: the fishhawk
MCP server env, and `.env` for fishhawkd host-dispatch. A local tag works there
because `docker run` pulls only a missing image. Rebuild it by hand after any
change under `deploy/gate-image/`, a pin bump, or frontend dependency changes:
`docker buildx build --load --build-context frontend=./frontend -t fishhawk-gate:local deploy/gate-image`. Operator
fallback, with no spec change: `FISHHAWK_GATE_ISOLATION=clone`.

The repository deliberately does NOT declare an in-repo `gate_container`
build. The runner builds a declared Dockerfile with `--network=none`, and this
Dockerfile's RUN steps need the network (apt-get, curl), so a declared build
works only off a warm layer cache (#4060).

**Operator walk — required before setting `FISHHAWK_GATE_IMAGE` for this
repository (approval conditions 5 and 6).** In-loop the implement gate proves
the pieces, not the full in-container verify. Before enabling:

1. Build the gate image (`docker buildx build --load --build-context frontend=./frontend -t fishhawk-gate:local
   deploy/gate-image`) and run fixture (n):
   `FISHHAWK_GATE_SELFHOST_IMAGE=fishhawk-gate:local scripts/test single -run
   TestGateContainer_SelfHostPgtestSuite ./runner/cmd/fishhawk-runner/`. It
   drives pgx + golang-migrate (the real `pgtest` external branch) over the
   mounted socket; record its `--- PASS: TestSharedContainer_SharesAndIsolates`
   line. (Recorded once on the #2137 slice-3 run against
   `fishhawk-gate:smoke-92445ead`: PASS.)
2. Run a full container-path verify through the runner and collect POSITIVE
   evidence, not just exit 0: the runner log's `gate_service_provisioned` /
   `gate_service_removed` pair, and pgtest-backed `--- PASS` lines (or a
   non-zero test count) for `backend/internal/pgtest` and a pgtest consumer
   package in the in-container `go test` output, with no
   `FISHHAWK_SKIP_INTEGRATION` skip line. What `scripts/test verify` does in
   there, examined for this walk: every docker helper (lease, sweep, reap)
   opens with `command -v docker || return`, so with no docker CLI they no-op
   rather than fail or skip the run; `scripts/test` never sets
   `FISHHAWK_SKIP_INTEGRATION`; and the container env allow-list (`TZ`/`LANG`/
   `TERM`, `LC_*`, `CGO_*`, an explicit `GO*` tuning set) cannot carry a host
   `FISHHAWK_SKIP_INTEGRATION` in. A suite that skipped anyway shows as
   `--- SKIP`, which the walk must treat as a failure.

## Never-executed gates → category C

**Classification is OUT OF BAND (#3448).** The runner's exec seam carries a
`gateDisposition` beside the output and exit code
(`runBoundedGateArgvDisposed` / `runBoundedGateCommandDisposed` in
`runner/cmd/fishhawk-runner/main.go`; the un-suffixed names are one-line
delegates that drop it, so every pre-existing caller is unchanged and there
is still one containment implementation), `runGateInContainer` returns one
per pre-exec branch, and `runVerifyCommittedTree` returns it as a FOURTH
value that the two classifying gate sites (`runVerifyFixLoop`,
`runVerifyGateCommitted`) read. Nothing matches a literal in the verify
output any more — that output is untrusted, and a test that printed the
refusal literal as its first line must not be able to steer its own red tree
to category C (`isGateIsolationRefusal` is deleted;
`TestRunVerifyFixLoop_PrintedRefusalLiteralIsNotRefused` pins the
counterfactual). The `gate isolation refused:` lead survives as operator-facing
TEXT in the refusal message and the FailureReason only. Of
`runVerifyCommittedTree`'s SIX production call sites (the fix loop's scoped
pass + full re-verify, the single-shot gate's run + absorb re-run, and the
#960 strict re-verify's run + absorb re-run), the first four read the
disposition in full and the #960 pair reads it for the `timed_out` case ONLY
(#3383) — that site otherwise keeps its `isReverifyInfraFailure`
classification, out of scope for #3448.

The five dispositions, by classification:

- **`executed`** — the argv ran (or the tolerant tmp-dir / clone `skipped`
  branch fired); output + exit code are the verdict, classified exactly as
  before. The zero value, so a `_`-receiving call site and the `skipped`
  branches are never category C by construction
  (`TestRunVerifyCommittedTree_SkipIsExecutedDisposition`).
- **`refused`** — a `refused` selection makes the seam return
  `gate isolation refused: <reason> (mode=… profile=… image=… runtime=… safe=…)`
  and `-1` WITHOUT executing. **Category C**: `runVerifyCommittedTree` reports
  `failed` (never the tolerant `skipped`), `runVerifyGateCommitted` wraps
  `gitops.ErrVerifyInfraFailure` + `errGateIsolationRefused` and skips the
  infra-flake absorb, and `runVerifyFixLoop` breaks with `verify_gate_refused`
  and never re-invokes the fix agent.
- **`unavailable`** — the container path failed BEFORE exec for a reason on
  the HOST, not in the tree: visible-cache root creation, the lint-cache dir,
  the resolved-path mount-guard refusal, the host `GOMODCACHE` probe or
  `go mod download` (an offline host), the runner-owned docker config mint,
  endpoint binding, a credential helper that did not answer within its bound
  (`container_credentials_blocked`, #4046), the gate-service
  argv, or ANY gate-service provisioning step (#2137: volume create, run,
  readiness, bootstrap). The gate never
  executed, so its verdict says nothing about the tree — the same argument
  the refusal rests on — so it is **category C** exactly like a refusal:
  `runVerifyGateCommitted` wraps `gitops.ErrVerifyInfraFailure` +
  `errGateContainerUnavailable` (distinguishable from a refusal and from a
  persistent infra signature with `errors.Is`), `runVerifyFixLoop` breaks
  with `verify_gate_unavailable`, neither absorbs and neither invokes the fix
  agent. One row per branch, including a stubbed endpoint binder, in
  `TestRunGateInContainer_PreExecFailures`; the classification end to end in
  `TestRunVerifyFixLoop_ContainerUnavailableIsCategoryC` and
  `TestRunVerifyGateCommitted_ContainerUnavailableIsCategoryC`. A seed
  failure with a transient module-proxy transport signature is re-run at most
  twice inside the one seed budget first (#5810, `gate_seed_retry`); one that
  survives is still `unavailable`, now with `persisted through N attempts`
  (`TestRunVerifyGateCommitted_SeedFlakeFailureIsCategoryCForEveryShape`,
  `TestRunVerifyFixLoop_SeedFlakeFailureIsCategoryCForEveryShape`). Trade-off,
  stated: a `go mod download` failure can in principle be tree-caused (a
  bogus `require`) and now parks category C on the container path where the
  host path fails it category B at build; bounded by the failure-safety
  argument `isVerifyInfraFailure` documents — the push decision reads the
  verify OUTCOME, never the classification, so a red seed costs an operator
  `retry_stage`, never a verified-tree bypass.
- **`checkout_refused`** — the host-side seed refused the checkout's OWN
  module metadata (`errors.Is(err, ErrSeedCheckout)`: a symlinked `go.sum`, a
  `replace` outside the checkout). That is TREE-attributable, so it keeps the
  executed-failure classification (category A/B): the fix agent sees the
  message naming the refused file
  (`TestRunVerifyFixLoop_SeedCheckoutRefusedReachesFixAgent`). **Deliberate
  residual:** a legitimate tree whose `replace` target sits outside the
  checkout (`replace => ../sibling`) draws the same `ErrSeedCheckout` and
  reaches the fix agent with the refusing message rather than parking C.

- **`timed_out`** — the gate RAN but the runner's OWN per-exec deadline
  (`executor.verify.timeout`) expired before it returned, so
  `execBoundedHostArgv` SIGKILLed the process group and NO verdict was
  reached (#3383). The host-exec seam reports it as a third return value
  (`timedOut`: child-context deadline exceeded while the parent context is
  live and the command did not return success; a parent cancellation — a
  runner shutdown — stays `-1/false`), and every path maps it to
  `gateTimedOut` — the container path after its `rm -f` KillArgv cleanup
  (`TestRunGateInContainer_TimedOutSeamIsTimedOutDisposition`).
  `neverExecutedInfra()` stays FALSE: the gate executed, it simply did not
  finish, so every site tests the value explicitly. **Category C at all
  four gates, no absorb (a re-run would cost another full timeout), no fix
  agent (a no-verdict fragment is nothing to fix)**: `runVerifyCommittedTree`
  appends the `--- fishhawk-runner: verify TERMINATED, no verdict ---`
  trailer and stamps `timed_out:true` on `verify_run`; `runVerifyFixLoop`
  breaks with `verify_gate_timed_out`; `runVerifyGateCommitted` wraps
  `gitops.ErrVerifyInfraFailure` + `errVerifyGateTimedOut`; the #960
  re-verify wraps `gitops.ErrVerifyInfraFailure`; the working-tree
  `runVerifyGate` wraps `errVerifyGateTimedOut` and `run()` maps it through
  `workingTreeGateFailureCategory`. The LAST execution's disposition
  governs, so an absorb re-run that itself times out is a timed-out gate.
  Long-form: `runner/cmd/fishhawk-runner/README.md` § "Timed-out gate".
- **`launch_failed`** — container path only (#5408, ADR-102 Amendment A1).
  docker and podman return the contained status for every code but their
  own 125 (the runtime failed), 126 (cannot invoke) and 127 (not found), so
  those three collide with "the change failed". A committed-tree verify
  therefore runs behind the launch-marker wrapper (`WrapLaunchMarker`): `sh`
  prints `fishhawk-gate-launched:<nonce>` (a fresh 32-hex `NewLaunchNonce`
  per exec) on its own stdout line, then `exec`s the verify argv verbatim.
  `runGateInContainer` strips that line from every marked exec's output
  (`CutLaunchMarker`: only a WHOLE line counts, so an argv echo does not),
  and a 125/126/127 exit (`IsRuntimeLaunchExit`) with NO marker line and no
  timeout is `gateLaunchFailed`, logged `gate_container_launch_failed`. The
  same codes AFTER the marker are the command's own status (`executed`).
  `neverExecutedInfra()` and `hostUnavailable()` are TRUE: category C at
  every committed-tree gate (the fix loop's `verify_gate_unavailable` arm,
  `errGateContainerUnavailable` at the single-shot gate and the #960 strict
  re-verify, reverify-resume's never-executed arm), never the fix agent; the
  merge-candidate verify reports `not_executed` / `verify_gate_launch_failed`.
  Only VERIFY gates are marked (`withLaunchMarker` at
  `runVerifyCommittedTreeEnv`): their argv is already `sh -c <command>`, so the
  wrapper adds no image requirement, while diff coverage, counterfactuals and
  specialist jobs keep their argv verbatim. Residual: a tree-declared image
  controls its own `sh` and can suppress the marker, which reaches only
  category C / `not_executed`, never a pass or a fix-up. Pinned by
  `TestCutLaunchMarker`, `TestWrapLaunchMarker_HostShellExecsArgvVerbatim`
  and `TestRunGateInContainer_LaunchMarker`.

Every pre-exec output (refusal text included) matches none of
`isVerifyInfraFailure`'s classes, so a never-executed gate is never absorbed
as a flake.

**Both `run()`-level committed-gate call sites now agree on category C
(#3449).** The fix-loop path (`executor.verify.max_iterations > 0`) always
routed `verify_gate_refused` to category C. The DEFAULT single-shot path
(`max_iterations == 0`, `runner/cmd/fishhawk-runner/main.go`'s `res.OK &&
!appliedFixup && stageType == "implement"` block) used to hardcode category B
for EVERY `runVerifyGateCommitted` error, contradicting this section. It now
maps the returned error through `committedGateFailureCategory`:
`errors.Is(err, gitops.ErrVerifyInfraFailure)` → category C — covering BOTH
the gate-isolation refusal above (`errGateIsolationRefused`) and the
post-absorb persistent infra signature (#2645) below — and everything else
(a red committed tree, `gitops.ErrCommittedTestsFailed`) stays category B.

## Bind-mount sources on Docker Desktop

Docker Desktop for Mac shares `/Users`, `/Volumes`, `/private`, `/tmp` and
`/var/folders` by default, so `os.MkdirTemp` sources mount; on a host with a
narrower file-sharing list the runtime's own error surfaces in the gate output
— set `TMPDIR` to a shared path.

## End-to-end fixtures (`runner/cmd/fishhawk-runner/gateisolation_e2e_test.go`)

Docker-gated fixtures cross gateiso → the runner wiring → a REAL runtime and
the pinned image `docker.io/alpine/git:v2.47.2` (`FISHHAWK_GATE_TEST_IMAGE`
overrides; manifest verified 2026-09-15). `requireGateImage` runs ONCE per
process: `DetectRuntime` over `DefaultProbes` under a bounded context (skip
naming `Runtime.Reason` when unsafe or absent), a pull (skip naming the
runtime error), then an in-image check that executes `sh -c 'echo ok'` past
the git `ENTRYPOINT` and resolves every binary the fixtures need (skip naming
the missing one). The pull and the check (and `requirePostgresImage`'s, and
`TestGateContainer_EntrypointResetSmoke`'s pull) run like the runner's own
post-selection calls, credential-free (#4337, `gateimagecheck_test.go`):
`gateTestImageEnv` mints `NewAnonymousDockerConfig` and binds it with
`BindEndpointEnv`, and the argv carries `EndpointArgs`, so neither the
operator's `credsStore` nor an ambient `DOCKER_HOST`/`DOCKER_CONTEXT` is
consulted. Each exec goes through `runImageCheckCmd`: the child leads its own
process group, a deadline kills the WHOLE group (`Cmd.Cancel`), and
`Cmd.WaitDelay` closes the output pipe even when a grandchild still holds it.
Before this, a locked-screen `docker-credential-desktop` grandchild kept
`CombinedOutput` blocked past the 5-minute check deadline until the test
binary's 10-minute timeout. A deadline still SKIPS naming the reason, so the
sentinel below is unchanged. Each
docker-gated fixture increments `dockerFixturesRan` at its END; `TestMain`'s
sentinel (main_test.go) fails the binary when an INDEPENDENT runtime probe — a
raw `docker version`/`podman version` plus a local-socket `Lstat`, never
`DetectRuntime`'s own verdict (approval condition 3) — sees a runtime but no
docker-gated fixture ran, so an all-skipped run on a docker host (including
docker-present-but-image-unpullable) is a loud failure, not a green. That
eligibility routes through `gateE2EEligible(probe, detect)` (#3448 note 4),
which returns `probe()` and is handed `DetectRuntime` precisely so
`TestGateE2ESentinel_FiresOnIndependentProbeNotDetectRuntime` can inject a
counting UNSAFE detect stub and assert eligible with ZERO detect calls on
every host — no runtime skip, no refused-state theater.

| Fixture | Proves |
|---|---|
| (a) `TestGateContainer_PrimaryGitUnreachable` | the verify gate's clone has its `.git` INSIDE `/work`; the primary's absolute path is unreachable; a planted hook + ref never reach the primary; `FISHHAWK_VERIFY_LOCK_PATH` is not injected on the container path. When git refuses `/work` as dubious ownership (#4390) the plant script also prints `mkdir: can't create directory '/hooks'`, because the empty `$(git rev-parse --git-dir)` substitution makes `plantCmd` target `/hooks` at the filesystem root |
| (b) `TestGateContainer_NoNetwork` | external `wget` and `wget` to a LIVE host-loopback listener both fail; no `eth*` interface (Docker Desktop's VM kernel lists tunnel pseudo-devices, so the assertion is eth-absence, not "only lo"). The listener SERVES HTTP (200 `ok`) and a host-side `http.Get` positive control must succeed BEFORE the container exec (#3448 note 3), so `loopback=failed` discriminates on `--network=none`, not on a dead listener |
| (c) `TestGateContainer_HostFSUnreadable` | a marker outside the four mounts is unreadable; the host-exec control reads it |
| (d) `TestGateContainer_NoDaemonSocket` | no docker/podman socket node inside; no socket under the mounts; the RUNTIME-side argv carries no socket token; a checkout with a planted unix socket is refused BEFORE the real seam |
| (e) `TestGateContainer_EnvAllowList` | runner credentials set in the runner's env are absent inside; `GOPROXY=off` and the cache pins present; `extraEnv` preserved |
| (f) `TestGateContainer_TimeoutKillsContainer` | `sleep 60` at a scaled 2s timeout → -1 within the bound and `ps -a` no longer lists the container |
| (g) `TestGateContainer_LinuxOwnership` | `id -u` is the runner's uid; on Linux a written file is owned by `os.Getuid()` |
| (k) `TestGateContainer_CacheSymlinkNeverReachesHost` | the cache invariant + symlink-safe cleanup, above |
| (l) `TestGateContainer_EndpointBoundAcrossContextSwitch` | selection recorded against the real socket, THEN `DOCKER_HOST`/`CONTAINER_HOST` redirected to an unreachable tcp endpoint and `DOCKER_CONTEXT`/`CONTAINER_CONNECTION` to a nonexistent context → the gate still runs on the validated daemon; the argv opens with the binding; the CLI env pins the validated socket with the redirecting variables dropped |
| (m) `TestGateContainer_PostgresServiceReachableAndContained` | with `FISHHAWK_GATE_SERVICES=postgres` and the Postgres image as the gate image (it carries `psql`): `select 1` over the injected `FISHHAWK_TEST_PG_URL` prints 1; the role is `rolsuper=false, rolcreatedb=true, rolcreaterole=true, rolbypassrls=true` (#4050), `CREATE DATABASE` works, `CREATE ROLE` prints its `CREATE ROLE` command tag, `COPY … TO PROGRAM`, `GRANT pg_execute_server_program TO CURRENT_USER`, `CREATE ROLE … SUPERUSER` and `ALTER ROLE postgres` are `permission denied`, the superuser cannot connect without its password, and its password appears nowhere in the gate output, env or argv; the containment set (no external or host-loopback egress after a positive control, no `eth*`, no daemon socket, only the Postgres socket under `/pgsock`, `/pgsock` and `/etc/passwd` mounted `ro` per `/proc/mounts`, `id -un` resolves, `FISHHAWK_GATE_CONTAINER=1`); host-side inspect via `gateServiceObserver` (NetworkMode none, one named-volume mount and a PGDATA tmpfs, no bind, no port, CapDrop ALL); `rm -f -v` + `volume rm` recorded and nothing left on the daemon; counterfactual: the same DSN with services UNSET fails to connect |
| (o) `TestGateContainer_CacheVolumeWarmWithinProcessFreshAcrossProcesses` | `FISHHAWK_GATE_CACHE=process` (#3967): state A's exec 1 prints the runner uid, `GOCACHE=/gatecache/gocache` and WRITES a marker into it (the prepare helper's ownership, live); A's exec 2 finds the marker (warm within a process); state B — a second runner process, a different run/stage — mounts a different volume and finds nothing (fresh across processes); the positive control C (cache off) does NOT see its own exec-1 marker, so warm discriminates on the volume; A's gate argv mounts `/gatecache` BY NAME (a volume that `BelongsTo` A's run/stage, never an absolute path) beside `--network=none`; a host-side `volume inspect` shows the `org.fishhawk.gate-cache` label before `A.cleanup()` and fails after it |
| (p) `TestGateContainer_PublicPullIgnoresBlockingCredsStore` | #4046, docker only: with the inherited `DOCKER_CONFIG` naming a `credsStore` whose helper never answers, the PRECONDITION is that a direct `docker pull` under it, in its own process group, has NOT completed within 15s and did invoke the helper (then the group is killed; a completed pull FAILS the fixture as non-discriminating); `DetectRuntime` under the same config stays SAFE with zero helper calls; a declared tag-only image (always pulled) then passes the gate, the pull ran under the runner-owned config, the helper was never invoked, and `cleanup()` removes the minted dir |
| (q) `TestGateContainer_SafeDirectoryOverRootOwnedMountPoint` | #4390: with `/work` NOT a bind (so the daemon creates the mount point root-owned on every runtime, reproducing Docker Desktop's uid-0 bind root) and `/work/.git` the test uid's repository, the PRECONDITION arm (the production argv minus every `GIT_CONFIG_COUNT`/`KEY_n`/`VALUE_n` pair) prints `detected dubious ownership`, else the fixture skips naming that the runtime presents the mount point as the runner's uid; the PINNED arm (the argv as `BuildArgv` renders it, carrying `GIT_CONFIG_KEY_n=safe.directory` paired with `GIT_CONFIG_VALUE_n=/work`) prints `inside=true` and `status=ok` with no `dubious` line |
| (s) `TestGateContainer_ResourceBoundsApplied` | #5663: with `FISHHAWK_GATE_MEMORY=512m`, `FISHHAWK_GATE_CPUS=1` and `FISHHAWK_GATE_SERVICES=postgres`, a concurrent `inspect` of the LIVE gate container and an `inspect` of the provisioned Postgres service each show `HostConfig.Memory=536870912` and 1e9 nano-CPUs (`NanoCpus`, or podman's `CpuQuota`/`CpuPeriod`), and the gate prints `GOMAXPROCS=1` and `FISHHAWK_TEST_P=1`; the unbounded control shows `Memory=0`, `NanoCpus=0` and no `FISHHAWK_TEST_P` or `GOMAXPROCS`, so the bounded arm discriminates on the bound |
| (t) `TestGateContainer_OOMKilledClassified` | #5807, ADR-102 A2: with `FISHHAWK_GATE_MEMORY=64m` the gate run is the retained, labelled shape. The gate shell captures 536870912 bytes in a shell variable (`x=$(head -c 536870912 /dev/zero \| tr '\0' a)`), so the shell itself must hold them. The exec is `gateOOMKilled`, the runtime's inspect answered `true`, the output ends with the trailer naming `FISHHAWK_GATE_MEMORY=64m`, and `ps -a --filter name=<gate>` lists nothing afterwards. Control (A2.3): a non-init CHILD shell SIGKILLs itself, so the gate exits 137, the inspect answers `false` and the exec stays `gateExecuted`. #5969: the oom arm runs once. Only the ADR-102 A2.5 detection residual skips, naming A2.5 and the observed answers: the exec is `gateExecuted`, exit 137 and exactly one raw inspect answer `false`. Every other non-attested shape fails, as pinned by the hermetic `TestGateContainer_OOMAttestationResidual`. A persistent A2.5 skip on runner-main-b means the live attestation proof is not exercised on that leg. The binding proof is then the hermetic `TestRunGateInContainer_OOMKilled`, `TestParseOOMKilled` and `TestOOMKilledInspectArgv` tests, plus `plain_sigkill_control` |
| (n) `TestGateContainer_SelfHostPgtestSuite` | OPT-IN (`FISHHAWK_GATE_SELFHOST_IMAGE`, the built `fishhawk-gate` image; counts toward the sentinel only when opted in and run): the REAL `pgtest` suite of the committed HEAD runs in the gate image over the socket DSN — pgx + golang-migrate, template bootstrap, per-test databases — exit 0, the PASS line, no `--- SKIP` |
| (measure) `TestGateMeasure_ThreeWayFullVerify` (`gatemeasure_test.go`) | OPT-IN (`FISHHAWK_GATE_MEASURE_IMAGE`), NEVER counted toward the sentinel: the three-way full-verify walk of § "Persistent cache volume"; its pure helpers run in-loop via `TestGateMeasureHelpers` |
| (h) `TestGateClone_PlantedRefNeverReachesPrimary` | clone path: plant never reaches the primary, lock path injected; the `git worktree add` sibling DOES leak the plant |
| (i) `TestGateCloneSandbox_NoNetwork` | Linux-only: a loopback connect fails under `clone-sandbox` through `runBoundedGateCommand` and succeeds under the host-exec control |
| (j) `TestGateHosted_RefusesEndToEnd` | hosted + auto with a REALLY detected runtime whose endpoint is pinned remote (`DOCKER_HOST=tcp://…` via the Getenv probe) → single-shot gate category C, fix loop category C, fix agent never invoked, verify command never ran |

`runner/cmd/fishhawk-runner/main_test.go` pins the #3449 fix at the `run()`
level, on the DEFAULT `max_iterations == 0` call site, driving the refusal
through the REAL `configureGateIsolation(os.Getenv, gateiso.DefaultProbes())`
(the same `DOCKER_HOST`/`CONTAINER_HOST` remote-endpoint recipe as (j), since
`run()` re-derives gate isolation from `os.Getenv` on every invocation and
overwrites the process-wide state — `installGateState` cannot inject the
refusal here): `TestRun_VerifyGateCommitted_HostedRefusal_CategoryC` (hosted
profile refusal → category C, verify command never executed) and
`TestRun_VerifyGateCommitted_PersistentInfraFailure_CategoryC` (a lint-lock
signature persisting past the one-shot absorb → category C, two `verify_run`
events, one `verify_infra_flake_retry`). `TestRun_VerifyGateCommitted_DriftExcludedFailureBlocks`
is the over-broadening guard: a genuine red committed tree still classifies
category B.

## What the sibling issues own

- [#2135](https://github.com/kuhlman-labs/fishhawk/issues/2135) (E51.2) — recording
  the selection on GATE EVIDENCE: landed — see § "Evidence (#2135)". The backend
  records it as a `gate_isolation_recorded` audit row and surfaces it on the
  gate view.
- [#2136](https://github.com/kuhlman-labs/fishhawk/issues/2136) (E51.3) — the
  per-project gate image: landed as the workflow-v2 `gate_container` block,
  § "Declared gate image". It replaced the originally proposed
  `diff_coverage`-only image field: every gate kind, `diff_coverage`
  included, runs in the declared image. This repository does not declare one
  yet (`.fishhawk/workflows.yaml` is unchanged); `gate_container` is also the
  reserved future home of the gate services (`gate_container.services`),
  which today are the operator-side `FISHHAWK_GATE_SERVICES`.
- [#2137](https://github.com/kuhlman-labs/fishhawk/issues/2137) (E51.4) —
  daemon-dependent gate commands under the container path: landed as the
  runner-provisioned Postgres service, § "Gate services (#2137)". This
  repository sets `FISHHAWK_GATE_IMAGE` (the digest-pinned `fishhawk-gate`)
  TOGETHER with `FISHHAWK_GATE_SERVICES=postgres`, and only after that
  section's operator walk is green. `scripts/test lint|verify
  --in-gate-image` (E51.17 / #3966) is unchanged: it provisions no service,
  so it still runs only the Docker-free legs (`verify --no-tests`) and is CI
  parity, not isolation.
- [#2138](https://github.com/kuhlman-labs/fishhawk/issues/2138) (E51.5) — the
  operator-facing posture docs: landed in
  [`docs/deploy/self-hosted.md`](../../../docs/deploy/self-hosted.md) §
  "Runner gate isolation (ADR-063)" (runtime requirement, never the host
  Docker socket, the per-path table including the macOS egress gap, the
  declared profile, the #2136 / #2137 / #3967 limits, the Docker Desktop
  credential-helper hang) and
  [`docs/deploy/hosted-regional.md`](../../../docs/deploy/hosted-regional.md) §
  "Runner gate isolation under hosted", with a runner-host checklist in
  `runner/README.md` § "Gate isolation" and pointer rows in
  `docs/ARCHITECTURE.md` §10. The image those docs point a self-hosted runner
  of this repository at is `fishhawk-gate` (`deploy/gate-image/`).
