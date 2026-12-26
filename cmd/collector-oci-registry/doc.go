// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Command collector-oci-registry is the Eshu OCI registry collector
// entrypoint. With no arguments (or --sdk-stdio) it serves one claim: it
// reads one collector-sdk/v1alpha1 request from stdin and writes one result
// to stdout. With the seed subcommand it writes its own binary and manifest
// into a directory so an init container can install the component without a
// shell.
package main
