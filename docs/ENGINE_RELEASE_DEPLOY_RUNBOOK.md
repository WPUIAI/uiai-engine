# UIAI Engine parent release + OVH worker deploy runbook

Status: active runbook
Scope: parent UIAI Engine worker release, distinct from Cockpit child release

## Relationship to Cockpit

Cockpit is a child application under `apps/cockpit` and continues to use the existing Cockpit workflows (`cockpit-release.yml`, `deploy-cockpit.yml`, and related auto-retry/audit workflows). The parent UIAI Engine worker has its own release/deploy workflow:

- `.github/workflows/engine-release.yml`
- `scripts/deploy-engine-ovh.sh`

## Release tags

Parent engine release tags must start with one of:

- `engine-v*`
- `uiai-engine-v*`

Cockpit release tags remain `cockpit-v*`.

## What parent release does

On a parent engine tag push, `UIAI Engine Release + OVH Deploy`:

1. Checks out the repo.
2. Runs `go test ./...`.
3. Builds `./cmd/uiai-engine` as `uiai-engine-linux-amd64`.
4. Embeds version/build time through `-ldflags`.
5. Creates GitHub OIDC build-provenance attestations for every release binary and checksum.
6. Creates or updates the GitHub Release with:
   - `uiai-engine-linux-amd64`
   - `uiai-engine-linux-amd64.sha256`
7. Deploys the same artifact to the OVH UIAI worker service.
8. Verifies hash, service health, and local browser smoke on OVH.

Build, deploy, and publication run on disposable GitHub-hosted runners. The
persistent OVH Actions runner is not part of this release path.

Before creating an immutable Engine tag, dispatch `Engine Release Qualification`
on the exact prepared `main` revision and require its strict preflight to pass.
That job also uses a disposable GitHub-hosted runner.
Pull-request runs allow a verified ancestor manifest while still executing the
strict test/build gates. Manual dispatch on prepared `main` keeps the exact
HEAD-or-parent manifest requirement before tag creation.

## OVH deploy target

Default target values:

- Host: configured by GitHub secret `OVH_UIAI_SSH_HOST`.
- User: root by default in the workflow SSH config.
- Install root: `/home/wpuiai/uiai-engine`.
- Service: `uiai-engine-ovh.service`.
- Health URL: `http://127.0.0.1:7456/health` (public, HTTP 200 required).

Optional repository/environment variables:

- `OVH_UIAI_INSTALL_ROOT`
- `OVH_UIAI_SERVICE_NAME`
- `OVH_UIAI_HEALTH_URL`

Required GitHub secrets:

- `OVH_UIAI_SSH_KEY`
- `OVH_UIAI_SSH_HOST`
- `OVH_UIAI_SSH_KNOWN_HOSTS` (pinned host-key line for the configured host)

The release workflow forces strict host-key checking against that pinned file.
An unknown or changed production host key stops deployment before upload.

Optional GitHub secrets:

- `OVH_UIAI_SSH_USER`
- `OVH_UIAI_SSH_PORT`

Do not commit keys or tokens.

## Manual dry run

```bash
ASSET_PATH=dist/uiai-engine-linux-amd64 \
REMOTE_HOST=vps-d09121de \
REMOTE_USER=root \
DRY_RUN=1 \
scripts/deploy-engine-ovh.sh
```

## Manual deploy/redeploy

```bash
ASSET_PATH=dist/uiai-engine-linux-amd64 \
REMOTE_HOST=vps-d09121de \
REMOTE_USER=root \
RELEASE_TAG=engine-vX.Y.Z \
scripts/deploy-engine-ovh.sh
```

## Proof checks

The deploy script verifies:

- Remote install root exists.
- Target service exists.
- Uploaded binary SHA256 matches local artifact.
- Previous binary is backed up under `backups/`.
- `systemctl restart uiai-engine-ovh.service` succeeds.
- Installed binary hash is printed.
- Public local health returns HTTP `200`; `401` is not readiness proof. The deploy script makes at most 20 attempts, with three-second request limits and one-second intervals, and preserves the final response on failure.
- Every configured worker's running `/proc/<MainPID>/exe` digest matches the released binary. An updated file on disk with an old failover process is not a completed deployment.
- `python3 scripts/test_deploy_health.py` exercises the exact readiness gate for delayed startup, persistent connection failure, and unauthorized responses; canonical preflight runs it.
- Local OVH browser smoke opens `https://example.com`, confirms screenshot presence, and closes the session.

## Public domains

This workflow **does not** rewire public hostnames. It deploys the operable OVH worker only. Public route cutover for `ai.wpuiai.com` / `fpv.wpuiai.com` remains a separate W14a proof window.

## Rollback

On OVH, prior binaries are backed up under:

```text
/home/wpuiai/uiai-engine/backups/
```

Rollback pattern:

```bash
ssh ovh 'cp -a /home/wpuiai/uiai-engine/backups/uiai-engine.TAG.TIMESTAMP /home/wpuiai/uiai-engine/uiai-engine && systemctl restart uiai-engine-ovh.service'
```

Then rerun local health and browser smoke.
