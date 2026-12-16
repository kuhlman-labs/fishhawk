---
id: ADR-001
title: "Store"
status: accepted
issue: https://forge.example/orchard/archive/issues/101
supersedes: []
superseded_by: []
amended_by: ["ADR-003"]
applies_to: ["src/**"]
---

# ADR-001: Store

## Context

- Encode records as UTF-8.

## Decision

Accepted for src.

### Writes

- Store each record.
  - Preserve its key.
  - When online, wait for confirmation.
  - When offline, queue the write instead.

### Encoding

- Encode records as UTF-8.

## Consequences

- **Record metadata.** amends: []; supersedes: []; applies_to: ["src/**"]
