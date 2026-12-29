# eshu-collector-oci-registry docs

Welcome in. This collector reads one OCI registry repository and hands Eshu
checked facts. If you're new here, start with getting started and
concepts. If you're here for an exact setting or fact kind, jump to
the reference; if prose and reference ever disagree, trust `manifest.yaml`
and `go.mod` first, then fix the prose.

| Page | What's in it |
| --- | --- |
| [Getting started](getting-started/README.md) | The fastest honest path to a first successful claim |
| [Concepts](concepts/README.md) | What this is, why it's shaped this way, and the lines it won't cross |
| [Configuration](reference/configuration.md) | Every setting, credentials, limits, identity on a switch, and exact version pins |
| [Facts](reference/facts.md) | The seven fact kinds, schemas, and confidence, mirroring the manifest |
| [Telemetry](reference/telemetry.md) | Live OTEL metrics, explicit buckets, spans, and canonical stderr JSON logs |
| [Seed and enable](guides/seed-and-enable.md) | Installing the image into a component folder and getting an activation live |
| [Operate](guides/operate.md) | Day-to-day signals: what the host shows you and every failure class |
| [Troubleshoot](guides/troubleshoot.md) | When a claim keeps failing and you only have a class to go on |
| [Release](guides/release.md) | Building, testing, tagging, and verifying a published image |
| [Diagrams](diagrams/README.md) | Every diagram in one place, each with a text version |

Related: [example config](../config.example.yaml),
[manifest](../manifest.yaml),
[grant requests](../grant.example.json),
[CONTRIBUTING.md](../CONTRIBUTING.md), and back to the
[project README](../README.md).
