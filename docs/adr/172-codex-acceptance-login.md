---
id: ADR-172
title: "Allow opt-in ChatGPT login for Codex acceptance on the runner host"
status: accepted
date: 2026-12-13
issue: https://github.com/kuhlman-labs/fishhawk/issues/6373
supersedes: []
superseded_by: []
amends: ["ADR-050"]
applies_to: []
---

# ADR-172: Allow opt-in ChatGPT login for Codex acceptance on the runner host

Amends ADR-050 for one model endpoint on operator-managed runners.

## Context

Fishhawk supports a Codex subscription login when automatic acceptance credential isolation finds no environment-carried model key. The model destination list admits api.openai.com. During #6228, run a33c6365-75e3-49ff-8312-d3269acddb1f verified PR #6370 at 7a06198fa, then denied chatgpt.com:443 and exited without an acceptance verdict (audit 223091). The preview was available. A workflow target describes the system under test. It is the wrong place to configure model access.

## Options

1. Keep acceptance API-key only. This leaves subscription-only hosts unable to complete Codex acceptance.
2. Admit chatgpt.com for every provider. That adds a general web destination to unrelated runs.
3. Let the runner operator opt in for the existing Codex automatic host-login case. This limits the additional destination to a known executor and fallback condition.

## Recommendation

Choose option 3. The operator controls whether to accept the broader reach of a shared web origin.

## Decision

Accepted by the Captain on 2026-12-13.

1. Allow a local operator to opt in with the exact value FISHHAWK_ACCEPTANCE_CODEX_CHATGPT=1. Only the launch environment of an operator-controlled local runner or host dispatcher is trusted. The operator must control its configuration and the launcher independently of the candidate. Do not enable it for CI, shared untrusted launchers or repository-controlled job environments. Reject the grant on a detected GitHub Actions runner. Local detection alone does not establish trust. Run scripts/dev from an operator-trusted revision independent of the candidate. Pass the trusted host setting explicitly. Keep its source outside candidate-writable paths. Enable only where the operator accepts the exposure of data and sessions readable by that account. Prefer a dedicated OS account and home with no unrelated data. Read it before candidate or target overlays. Do not forward it to the agent or expose a workflow, target or plan setting. Missing or other values confer no grant.
2. Require the acceptance stage, resolved codex executor, automatic credential isolation with the existing model_credential_not_env_carried fallback, and active OS network confinement. If confinement is unavailable, the exception must stay closed. Do not add the destination for an environment-carried API key, another provider or isolation off or require. No login files are inspected. The fallback establishes neither a subscription nor the authentication method. A file-based API-key login can qualify too.
3. After credential selection and optional preview rebinding, derive one private per-invocation destination set for the proxy and confinement setup. For an otherwise eligible invocation prepare a provisional list with only chatgpt.com:443 added as a model destination. Construct the proxy before confinement setup. If confinement cannot be applied, close the expanded proxy and fail before agent spawn. Never give an unconfined process the expanded proxy. Retain proxy mediation, credential-file and SSH-agent restrictions, and the common destination list unchanged. No new direct connection, subdomain, alternate port or refresh host is authorized. Evaluate every subsequent destination, including redirects, independently. This grant creates no new target or backend permissions.
4. Record whether the grant took effect without logging credentials. Preserve preview identity, the signed outcome, evidence checks and merge requirements. Report a failed or expired login as a non-passing outcome, never as successful acceptance. Further model destinations require a separate decision.

## Consequences

This is a shared web-origin exception to ADR-050’s model API class and its no-exfiltration assumption. The proxy admits HTTP and CONNECT by host and port. It cannot prove HTTPS, restrict paths inside TLS or confine use to model traffic. Granting access exposes other services on that host. Because eligible invocations use fallback, an untrusted invocation may misuse an accessible authenticated session or send readable data to another account on that origin. A separate login profile alone does not isolate local files.

Require positive and negative tests for each eligibility condition, the host launch path, overlay resistance, destination matching, direct connection denial, expired login, unchanged common defaults and cross-invocation isolation. For a known subscription profile launched through scripts/dev, verify the deployed runner revision, effective grant, observed chatgpt.com:443 access, preview commit and a genuine signed verdict with evidence before declaring recovery. Disable the setting at the launcher and verify restored denial on a fresh invocation. Restart any persistent dispatcher through guarded deployment for each change. If login needs another destination, keep the incident open.

- **Record metadata.** amends: ["ADR-050"]; supersedes: []; applies_to: []
