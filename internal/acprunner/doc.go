// Package acprunner is the private, self-contained ACP runner core.
//
// Provider Bridge owns authentication, model identity, HTTP semantics, Core
// conversion, tracing, pricing and configuration. The runner owns exactly the
// things the gateway must not own: agent processes, their private
// environments, write-only provider credentials and turn lifetime. The two
// processes talk over a versioned, mutually authenticated, framed streaming
// RPC; nothing in this package is reachable from a consumer request path.
//
// Shape of the contract (design: docs/ACP-AND-MODEL-ROUTING-DESIGN.md):
//
//   - rpc.go carries the wire: length-prefixed JSON frames over mutual TLS,
//     a versioned handshake, per-method authorization, and ordered per-turn
//     update streams ending in exactly one typed terminal result. A broken
//     connection cancels every turn it owns. Turn start is never retried by
//     the transport.
//   - credentials.go carries provider secrets: write-only per-instance
//     versions, two-phase stage/bind keyed by the gateway's graph revision,
//     generation-scoped leases that turns hold until cleanup, revocation that
//     cancels only matching live leases, and crash reconciliation that drops
//     abandoned stages after checking durable references.
//   - session.go carries agent lifetime: one isolated process, HOME, XDG
//     directories, database and workspace per session; initialize and
//     negotiate, create the session, apply and confirm the exact model option,
//     then prompt; ordered text/reasoning/tool diagnostics; bounded
//     cancellation, kill and reap; no client filesystem or terminal
//     capabilities.
//
// The package depends only on the standard library, the pinned ACP Go SDK
// (v0.13.5, ACP protocol v1) and YAML for its own configuration file. It never
// imports internal/service, so the gateway (story 3C) consumes it through the
// Client type without creating a dependency cycle.
//
// Packaging seam (story 3B): cmd/acp-runner reads Config from one YAML file
// and exposes -check for a container readiness probe. Everything mutable lives
// under CredentialDir and WorkspaceDir so a container can mount those
// separately, and no credential is ever written to the workspace.
package acprunner
