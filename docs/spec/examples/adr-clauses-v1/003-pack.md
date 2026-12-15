---
id: ADR-003
title: "Pack"
status: accepted
issue: https://forge.example/orchard/archive/issues/103
supersedes: ["ADR-002"]
superseded_by: []
amends: ["ADR-001"]
applies_to: []
---

# ADR-003: Pack

## Context

Small files waste storage.

## Decision

Accepted.

### Amendment

- **Storage.** Pack records together using the encoding from ADR-001.

This amends ADR-001 and supersedes only the one-file rule of ADR-002.

## Consequences

- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: []
