# eshu-collector-oci-registry

In a nutshell: this collector reads one container-image repository
from an OCI registry and hands Eshu a checked summary of its tags and
image files. Eshu is the core system, and a collector is a small
helper that reads one outside system and turns what it finds into
facts (small, typed records). OCI is the open standard most container
registries speak, so Docker Hub, GHCR, ECR, and friends all work the
same basic way here. In Eshu's context graph and supply-chain pipeline,
these facts link container image digests, tags, referrers, and OCI
provenance annotations back to source repositories and forward to
running workloads. This collector only reads. It never pushes,
deletes, or changes an image.

```mermaid
flowchart LR
  A["OCI registry, one repository"] --> B["This collector"] --> C["Eshu host process"] --> D["Eshu core"]
```

Text version: one OCI registry repository, then this collector, then
the Eshu host process (it checks and stores the result), then Eshu
core. The collector never talks to Eshu's database directly.

## Good fit, bad fit

It's a good fit when Eshu needs to know which tags, images, and
attached files exist in one registry repository, refreshed on a
schedule Eshu controls.

It's a bad fit for publishing or deleting images, scanning image
contents layer by layer, or browsing a registry in general. You get
registry metadata for the repositories you set up, and that's the
whole job.

## How Eshu runs it

Eshu's component host starts the program for one claim (one job) at a time.
It sends one bounded `collector-sdk/v1alpha1` request on stdin and
reads one result from stdout: `collector --sdk-stdio`.
The collector gets no database, graph, queue, or lease handle.
The host checks the result and owns claims and commits.

## Required permissions and least-privilege token scopes

Every registry request this collector sends is an HTTP `GET` (`/v2/`,
tag lists, manifests and indexes, config blobs, referrers, and
pull-scoped token exchange). It needs read-only pull and manifest
permissions and zero push, tag-write, or delete permissions. Public
repositories can run with `auth_mode: anonymous` and no credentials.

| Registry (`provider`) | Least-privilege permissions / token scopes | Credential wiring |
| --- | --- | --- |
| GitHub Container Registry (`ghcr`) | Single repo: `read:packages` (PAT) or GitHub App `packages: read` on the target repo; exchanges at `ghcr.io/token` for `repository:<owner>/<image>:pull`. Org discovery (`org` set): classic PAT with `read:packages` for `GET /orgs/{org}/packages?package_type=container` (GitHub's Packages API can reject App installation tokens with HTTP `400`). No `write:packages` or `delete:packages`. | `auth_mode: host_minted` (single repo) or `bearer_token_env` |
| Amazon ECR (`ecr`) | `ecr:GetAuthorizationToken` plus read-only pull on target repositories (`ecr:BatchCheckLayerAvailability`, `ecr:GetDownloadUrlForLayer`, `ecr:BatchGetImage`, `ecr:ListImages`, or `AmazonEC2ContainerRegistryReadOnly`). Add `ecr:DescribeRepositories` only for account-wide discovery (when `repository` is omitted) and `sts:AssumeRole` only when `assume_role.mode: central_assume_role` is configured. No push or delete actions. | Worker AWS credential chain (or `assume_role`) |
| Azure Container Registry (`azure_container_registry`) | `AcrPull` role, or a repository-scoped token with `content/read` and `metadata/read`. No `AcrPush`, `AcrDelete`, or admin access. | `username_env` / `password_env` or `bearer_token_env` |
| Google Artifact Registry (`google_artifact_registry`) | `roles/artifactregistry.reader` (read-only pull and manifest/tag reads). No writer or admin roles. | `username_env` / `password_env` or `bearer_token_env` |
| Docker Hub (`dockerhub`) | Read-only Personal Access Token (or `auth_mode: anonymous` for public repositories); exchanges at `auth.docker.io/token` for `repository:<repo>:pull`. No Read & Write or Delete scopes. | `username_env` / `password_env` |
| Harbor (`harbor`) and JFrog Artifactory (`jfrog`) | Read-only pull access on the configured project or Docker repository key. No push or delete permissions. | `username_env` / `password_env` or `bearer_token_env` |

Secrets never go in config files, facts, logs, or errors. See
[Logins and credentials](docs/reference/configuration.md#logins-and-credentials)
for exact environment-variable rules and token-realm boundaries.

## Documentation

| Page | What's in it |
| --- | --- |
| [Documentation](docs/README.md) | Start here: the whole docs tree in one index |
| [Getting started](docs/getting-started/README.md) | The fastest honest path to a first successful claim |
| [Concepts](docs/concepts/README.md) | What it does, the facts story, identity and grants, and what it never does |
| [Configuration](docs/reference/configuration.md) | Every setting, credentials, limits, and identity on a switch |
| [Facts](docs/reference/facts.md) | The fact kinds, schemas, and confidence, mirroring the manifest |
| [Telemetry](docs/reference/telemetry.md) | Live OTEL metrics, explicit buckets, spans, and canonical stderr JSON logs |
| [Seed and enable](docs/guides/seed-and-enable.md) | Installing the image into a component folder and getting an activation live |
| [Operate](docs/guides/operate.md) | Day-to-day signals: what the host shows you and every failure class |
| [Troubleshoot](docs/guides/troubleshoot.md) | When a claim keeps failing and you only have a class to go on |
| [Release](docs/guides/release.md) | Building, testing, tagging, and verifying a published image |
| [Diagrams](docs/diagrams/README.md) | Every diagram, each with a text version |
| [Example config](config.example.yaml) | A full activation for one repository, ready to copy |
| [Manifest](manifest.yaml) | Component identity, fact list, and the core version range |
| [Grant requests](grant.example.json) | The seven producer grants this component asks core for |
| [Contributing](CONTRIBUTING.md) | The lane contract and the local check |

## Related repos

- [Eshu core](https://github.com/eshu-hq/eshu) is the host that runs
  this collector.
- [Eshu documentation](https://github.com/eshu-hq/eshu/blob/main/docs/public/index.md)
  is the central docs index, including
  [Supply-Chain Traceability](https://github.com/eshu-hq/eshu/blob/main/docs/public/supply-chain-traceability.md),
  [Collector and Reducer Readiness](https://github.com/eshu-hq/eshu/blob/main/docs/public/reference/collector-reducer-readiness.md),
  and the [Repository Map](https://github.com/eshu-hq/eshu/blob/main/REPOSITORIES.md).
- [eshu-sdk](https://github.com/eshu-hq/eshu-sdk) holds the SDK modules
  pinned in `go.mod` for this repo.
- [eshu-deploy](https://github.com/eshu-hq/eshu-deploy) is related
  reading for deployment examples. It isn't a build dependency, and
  nothing in this tree references it outside this list.

Exact pins live in [configuration](docs/reference/configuration.md). Short
version: `github.com/eshu-hq/eshu-sdk/collector v0.6.0`,
`github.com/eshu-hq/eshu-sdk/otel v0.1.0`,
`github.com/eshu-hq/eshu-sdk/runtimecontract v0.5.0`, and
`github.com/eshu-hq/eshu-sdk/factschema v0.2.0`, on Go `1.26.12`.

## Development

Run `make ci` before you push; it's lint, tests, and the race suite,
same as CI.

## Contributing, security, and license

[CONTRIBUTING.md](CONTRIBUTING.md) has the details, including a plea
not to weaken the parity, hostile-input, or boundary tests to land a
change. Please report a suspected vulnerability or credential leak
privately through
[GitHub Private Vulnerability Reporting](https://github.com/eshu-hq/eshu/security/advisories/new)
instead of opening a public issue; see the organization
[security policy](https://github.com/eshu-hq/.github/blob/main/SECURITY.md)
for details. MIT, in [LICENSE](LICENSE).
