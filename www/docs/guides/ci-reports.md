---
id: ci-reports
title: Serve a CI report on the dashboard
sidebar_position: 6
---

# Serve a CI report on the dashboard

A failing CI job often leaves a website behind: a Playwright visual regression report, a Lighthouse run, a coverage
report. GitHub keeps it only as a zip artifact, so looking at it means downloading and unpacking it. NetFoundry
Preview can serve it behind the dashboard's login instead, and link it from the preview comment and the dashboard row.

## 1. Name the report in `.nfpreview.yml`

```yaml
reports:
  - workflow: visual-regression.yml
    artifact: visual-regression-report
    dir: playwright-report
    title: Visual diff
```

The report is then served at `<dashboard_url>/reports/<preview>/visual-regression-report/`, for signed-in users only.
Every field is in the [repository configuration reference](../reference/repo-config.md#reports).

The workflow only has to upload the artifact, which most already do:

```yaml
- uses: actions/upload-artifact@v4
  if: failure()
  with:
    name: visual-regression-report
    path: visual-regression/playwright-report/
```

## 2. Let the GitHub App read runs

In the App's settings, under **Permissions & events**:

- **Repository permissions, Actions:** Read-only. This lets the daemon look up a run and download its artifact.
- **Subscribe to events, Workflow run:** ticked, if you use the webhook way in (below).

GitHub asks each installation to accept the new permission. Until it is accepted, run lookups answer 403 and the
daemon logs them.

## 3. Pick how the daemon hears about a run

Either way in ends the same way. The daemon looks the run up through the GitHub API, checks that it is from the
repository itself and for a pull request with a preview, reads `.nfpreview.yml` at the run's commit, then downloads
the artifact.

### The App webhook

GitHub sends `workflow_run` to the App's webhook URL when a run completes. Nothing changes in the workflow. This is
the simplest choice, and it reaches the daemon however the App webhook already does.

### The run hook, over OpenZiti or HTTPS

A workflow step can tell the daemon itself: `POST /webhook/github/run` with `{"repo": "owner/name", "run_id": N}`.
The request carries no secret, because the daemon trusts only what the API says about the run. The most a forged
request can do is make the daemon fetch a report that a real run of a configured workflow produced. A second request
for the same run within a minute is dropped.

`tools/run-hook.py` sends it. With `NFPREVIEW_WEBHOOK_IDENTITY` set, it dials an OpenZiti service, so the hook needs
no public address. Without it, it posts to `NFPREVIEW_WEBHOOK_URL` over HTTPS.

```yaml
- name: Tell NetFoundry Preview about the report
  if: failure()
  env:
    NFPREVIEW_WEBHOOK_IDENTITY: ${{ secrets.NFPREVIEW_WEBHOOK_IDENTITY }}
    NFPREVIEW_WEBHOOK_SERVICE: ${{ vars.NFPREVIEW_WEBHOOK_SERVICE }}
  run: |
    curl -fsSLo run-hook.py \
      "https://raw.githubusercontent.com/openziti-test-kitchen/docpreview/main/tools/run-hook.py"
    pip install openziti
    python run-hook.py
```

The script reads `GITHUB_REPOSITORY` and `GITHUB_RUN_ID` from the runner. Put it after the upload step. Pull requests
from forks get no secrets, so the step has nothing to dial with; the daemon does not build forks anyway.

#### Over a zrok share

A zrok share is an OpenZiti service, and its share token is the service name. So the share that carries the App
webhook can also be dialed directly:

1. Forward the run hook through `nfpreview webhook-only` by adding `-path /webhook/github/run` to its command line.
   The [service unit](./linux-service.md) in `install/` already has it.
2. Enable a second zrok environment for the caller, on any machine. `zrok2` keeps its environment in `$HOME/.zrok2`,
   so give it a home of its own:

   ```bash
   mkdir caller
   HOME=$PWD/caller zrok2 enable <account token>
   ```

3. Give that environment access to the share, once:

   ```bash
   nfpreview zrok access -zrok-home caller/.zrok2 <share token>
   ```

   This creates the OpenZiti dial permission and keeps it. Do not use `zrok2 access private` for this: it removes
   the access when it exits. `nfpreview webhook-only` creates its share in open permission mode, so any zrok account
   can be given access.
4. Store `caller/.zrok2/identities/environment.json` as the repository secret `NFPREVIEW_WEBHOOK_IDENTITY`, and set
   the repository variable `NFPREVIEW_WEBHOOK_SERVICE` to the share token.

The same share now answers on its public URL and to the caller's identity over OpenZiti.

## What a reviewer sees

The comment's Preview cell gains a link after **Preview**, and the dashboard row gains one before **Open**. Both show
only while the report is for the commit the preview shows. A later passing run removes the report. Closing the pull
request deletes it with the preview.
