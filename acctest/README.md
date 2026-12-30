<!--
Copyright 2026 YugabyteDB, Inc.
SPDX-License-Identifier: MPL-2.0
-->

# Acceptance tests

The acceptance tests (`TestAcc*`) run against a **standing** YugabyteDB Anywhere
(YBA) and real cloud resources — the "fixture". The fixture is applied once and
left running. Tests create and destroy resources through YBA against it.

You almost never touch the fixture. The normal job is just: **log in, run tests.**

## Quick start (run the tests)

From the repo root:

```bash
make -C acctest auth   # 1. log in to GCP, Azure and AWS (browser, first time only)
make acctest           # 2. build the provider, fetch the env, run the suite
```

That's it. Step 2 automatically writes `acctest/env` from the standing fixture's
Terraform state the first time, then runs every `TestAcc*` (skipping the long
tier, `TestAccLong*`). Re-run `make acctest` as often as you like. To run the
long tier (multi-node universe deploys, about 40 min in total): `make acctest-long`.

The standing GCP, AWS and Azure YBA VMs have **no public address and no direct
internet ingress**. Every connection (UI, API, SSH) goes through a tunnel that
the cloud authenticates with IAM before any packet reaches the VM:

| Cloud | Tunnel | YBA endpoint |
| ----- | ------ | ------------ |
| GCP   | [IAP TCP forwarding](https://cloud.google.com/iap/docs/using-tcp-forwarding) | `127.0.0.1:9443` |
| AWS   | [EC2 Instance Connect Endpoint](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/connect-with-ec2-instance-connect-endpoint.html) | `127.0.0.1:9444` |
| Azure | [Azure Bastion](https://learn.microsoft.com/azure/bastion/native-client) | `127.0.0.1:9445` |

`make acctest` opens the tunnels itself (`acctest/with-yba-tunnel.sh`, the same
path CI and the fixture targets use). No extra terminal is needed. The GCP tunnel
opens as your gcloud login, which needs `roles/iap.tunnelResourceAccessor` (or
owner) on `byoc-dev`. The AWS and Azure tunnels open with your `byoc-dev` AWS
profile and your `az` login, and only when the env has those fixtures. Test runs carry each API leg as one multiplexed SSH connection (the
fixture SSH keys ride in the env), so the suite's per-process connection churn
never hits a relay's per-connection handshake, which flakes under burst. To
browse a UI, load the env and hold the tunnels open:

```bash
set -a && . ./acctest/env && set +a
acctest/with-yba-tunnel.sh sleep 86400   # then open https://127.0.0.1:9443
```

If you see `acctest/env doesn't exist - extracting from TF state`, that is normal
on the first run.

## Prerequisites

Install these CLIs and be a member of the `byoc-dev` GCP access groups:

- `terraform`, `go`, `make`
- `gcloud` (GCP login, done by `make -C acctest auth`)
- `aws` v2 and `az` (the AWS and Azure tunnels; the script adds the `bastion`
  extension to `az` if it is missing)
- `gh` (only needed for `push-github-secrets`)

`make -C acctest auth` is **idempotent** — running it again when you are already
logged in does nothing. The agent cannot run these logins for you (they are
interactive), so run it yourself.

## Troubleshooting

- **Auth error** (`could not find default credentials`, `Reauthentication
  failed`, `no usable gcloud login`, `403`): re-run `make -C acctest auth` —
  it detects expired sessions, not just missing ones.
- **`tunnel ... did not become ready`** (or `connection refused` to
  `127.0.0.1:9443`): the message names the cloud. For GCP, check that `gcloud`
  is installed and your login holds `roles/iap.tunnelResourceAccessor` on
  `byoc-dev`. For every cloud, check that the env is fresh (see below).
- **`connection reset by peer` or tests hanging mid-suite**: the env predates
  `YBA_SSH_PRIVATE_KEY_B64`, so the tunnel silently fell back to per-connection
  IAP forwards, which flake under test churn. Regenerate the env (below); in
  CI, refresh the `ACCTEST_ENV` secret with `make -C acctest
  push-github-secrets`.
- **Every test is SKIPPED**: the env was not loaded. Run `make -C acctest env`,
  confirm `acctest/env` exists, then `make acctest`.
- **Env looks stale** (after re-applying a fixture, or rotated keys): delete it
  and let it regenerate — `rm acctest/env && make acctest`.
- **Run a single test**:
  ```bash
  set -a && . ./acctest/env && set +a
  TF_ACC=1 go test -v -run TestAccGCPProvider_WithCredentials ./internal/provider/gcp/
  ```

## Managing the fixture (rare)

Only needed to first create the fixture, or to recreate/destroy it. It is slow
and creates real billable resources.

```bash
make -C acctest apply-gcp     # create or update a fixture (gcp / azure / aws)
make -C acctest destroy-gcp   # tear it down
```

Besides the install, each fixture sets the YBA runtime config keys the test
suite relies on (`yba_runtime_config` resources in `yba.tf`, through the
authenticated `yba.admin` provider alias). That alias takes its token from the
customer resource, so Terraform configures it only after the customer exists,
within the same apply.

For **gcp**, **aws** and **azure**, the apply and destroy targets open their own
tunnel (API plus an SSH leg for the YBA install and destroy-time `yba-ctl clean`
— the VM accepts nothing else). This works even on a first-ever apply: the tunnel legs
retry until the VM exists and the installer waits for SSH, so one `apply-gcp`
bootstraps end to end. These run as *your* gcloud, aws or az login. On GCP it
needs `roles/iap.tunnelResourceAccessor` (or project owner) on `byoc-dev`. On AWS
and Azure the target first creates the VM's SSH key alone, because the tunnel
needs it before the VM exists.

An AWS account holds one GitHub Actions OIDC provider. If `apply-aws` fails
because it already exists, set `create_github_oidc_provider = false` in
`aws/terraform.tfvars`.

Each cloud has its own fixture target (`apply-gcp`/`apply-azure`/`apply-aws` and
the matching `destroy-*`). The AWS fixture authenticates with the `byoc-dev` AWS
profile by default (override with the `aws_profile` var); the GCP and Azure ones
use the active `gcloud`/`az` login from `make -C acctest auth`.

Applying installs YBA via `yba_installer`, which needs a **YBA license file** at
the repo root named `yugabyte_anywhere.lic` (gitignored — it is a secret, kept
out of the repo). Obtain it out of band and drop it there before `apply-gcp`;
`terraform` validates the path at plan time and fails fast if it is missing.
This file is only needed to deploy YBA — CI never uses it, since the suite runs
against the already-installed standing YBA.

The OCI fixture runs its own YBA and authenticates with your `~/.oci/config`.
Its YBA VM has a public address that accepts only the ranges you name, so set
yours before every `apply-oci` and `destroy-oci`, and run the OCI tests from there:

```bash
export TF_VAR_operator_cidr_ranges='["203.0.113.7/32"]'   # your public address
```

The OCI tests run locally only: `push-github-secrets` leaves the OCI env out of
CI, because it holds a static API key.
`home_region` must be the tenancy's home region: it holds the IAM resources,
the YBA VM, and the single-zone second test region. `test_region` is the
two-zone test region and needs at least two availability domains.
The test API-key user, its group and the instance-principal dynamic group live
in `identity_domain`, an identity domain inside `compartment_ocid`, and the
policies attach to that compartment, so no tenancy-level IAM rights are needed.
OCI authenticates a domain's users and dynamic groups only in its home region
and its replica regions, so the domain must be replicated to `test_region`
(`oci iam domain enable-replication-to-region`); the plan fails otherwise.
Check `tenancy_ocid`, `compartment_ocid` and `identity_domain` in
`oci/terraform.tfvars`, run
`make -C acctest apply-oci`, then regenerate the env before running the OCI
tests (they skip while the `TF_VAR_OCI_*` variables are unset). Once
`apply-oci` has succeeded, `make -C acctest env` includes its output:

```bash
rm -f acctest/env && make -C acctest env
```

### Cleaning up after aborted runs

A test that is killed mid-run (Ctrl-C, a `go test` timeout, a cancelled job)
never reaches its destroy step, so what it created stays on the stand. A leaked
universe keeps its VMs and public IPs and can push the next run over a cloud
quota. To remove these leftovers, run:

```bash
acctest/clean-stand.sh            # print what would be deleted
acctest/clean-stand.sh --delete   # print it again, confirm, then delete it
```

The script finds objects by their test name (see
[Resource naming](#resource-naming)), on each fixture YBA (the OCI one when
its env is present) and in the clouds. It does not check their age. Run it only when no acceptance run is in
progress on any branch, or it also deletes that run's resources.

## CI

No cloud credential is stored in the env, in GitHub or in the Terraform state.
YBA authenticates to each cloud as its own VM (a GCP service account, an AWS
instance profile, an Azure managed identity). Each CI job signs in with the token
that GitHub issues to it, which `acctest/<cloud>/github.tf` trusts. The env still
holds the API tokens and SSH keys of the YBA VMs, which are of use only through
an authenticated tunnel.

The tests of the key arguments themselves (`TestAcc*_WithCredentials`, the
`yba_cloud_provider` AWS and Azure tests, the SAS token test, and the
encryption-at-rest tests that switch from a key) skip unless you export a key,
for example `TF_VAR_AWS_ACCESS_KEY_ID` and `TF_VAR_AWS_SECRET_ACCESS_KEY`.

CI reads the env from the `ACCTEST_ENV` GitHub Actions secret (written to
`acctest/env`, then sourced like a local run). The job signs in to GCP as
itself through workload identity federation, with no service account and no
key: `acctest/gcp/github.tf` lets this repository's jobs open the IAP tunnel to
the YBA VM. For the two long tests that create Google resources, the job gets a
one-hour token of the keyless service account in the same file. `make acctest`
then opens the tunnel the same way it does locally. Publish/refresh the secret, and the
variables the workflows sign in through (`GCP_WORKLOAD_IDENTITY_PROVIDER`,
`AWS_ACCTEST_ROLE_ARN`, `AZURE_ACCTEST_*`), after
re-applying a fixture:

```bash
make -C acctest push-github-secrets
```

## Layout

| Path                 | What                                                          |
| -------------------- | ------------------------------------------------------------- |
| `gcp/`               | GCP fixture: VPC, IAM, a YBA VM + install, a backups bucket, a Cloud KMS key and a dev-mode HashiCorp Vault VM for encryption at rest. |
| `azure/`             | Azure fixture: RG, VNet, managed identities for YBA and CI, a YBA VM + install, a backups account, a key vault key for encryption at rest. |
| `aws/`               | AWS fixture: VPC, IAM (instance role + CI role), a YBA VM + install, a backups bucket, a KMS key for encryption at rest. |
| `oci/`               | OCI fixture: two VCNs in two regions, an API-key user and an instance-principal dynamic group in an identity domain, an instance configuration, a backups bucket per region with a customer secret key, a vault key for encryption at rest, and its own YBA VM + install. In `make env` once applied; see above. |
| `resources/`         | Shared install assets (`yba-ctl.yml`, VM startup scripts).    |
| `auth.sh`            | Logs in to GCP, Azure and AWS for byoc-dev.                   |
| `clean-stand.sh`     | Lists, then on `--delete` removes, what aborted test runs left behind. |
| `GNUmakefile`        | The fixture and env targets.                                  |

## Resource naming

Tests name resources `<prefix>-<kind>-<random>` so parallel runs do not collide.
The prefix is `TF_ACCTEST_PREFIX` if set, otherwise `acc-<branch>` using the
branch's last path segment (`user/feature` becomes `feature`). The branch comes
from `GITHUB_HEAD_REF` / `GITHUB_REF_NAME` in CI, else the local git branch.
The OS image upgrade test uses `acc-osupgrade-<random>` instead, because the
permissions of the CI account match on that name.
