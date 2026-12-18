# roc

RunsOn CLI (`roc`) is a command line tool to manage and troubleshoot your [RunsOn](https://runs-on.com) installation.

Note: the CLI only works with RunsOn >= v2.6.3, and each stack must use the matching CLI version. For example, a stack running RunsOn v2.12.5 must be managed with roc v2.12.5.

## Table of Contents

### Core Commands
- [`roc connect`](#roc-connect) - Connect to GitHub Actions runner instances via SSM
- [`roc logs`](#roc-logs) - Fetch RunsOn server and instance logs for specific jobs
- [`roc interrupt`](#roc-interrupt) - Trigger spot interruptions for testing
- [`roc cleanup`](#roc-cleanup) - Delete a ref's caches and sticky-disk snapshots
- [`roc lint`](#roc-lint) - Validate and lint runs-on configuration files

### Sandboxes (RunsOn v4)
- [`roc sandbox run`](#roc-sandbox-run) - Run a command in a fresh sandbox and exit with its code
- [`roc sandbox new`, `fleets`, `ls`, `rm` & `roc info`](#roc-sandbox-new-fleets-ls-rm) - Start, list fleets/sandboxes, inspect and end sandboxes
- [`roc sandbox ssh`, `exec`, `cp`, `forward`, `extend`](#roc-sandbox-ssh-exec-cp-forward-extend) - Reach a running sandbox over Session Manager
- [`roc whoami` & `roc vault`](#roc-whoami--roc-vault) - Personal secrets, environment variables, and login files in Claude Code sessions
- [Sandbox URIs and roles](#sandbox-uris-and-roles)

### Stack Management
- [`roc stack config get`, `check`, `apply`](#roc-stack-config) - Read, validate and change a v4 stack's config: its images, runners, and products
- [`roc stack secrets list`, `set`, `unset`](#roc-stack-secrets) - List, set and unset a v4 stack's SSM SecureString secrets (`/runs-on/<stack>/secrets/...`)
- [`roc stack fleets ls`](#roc-stack-fleets) - See a v4 stack's fleets across GitHub, Sandbox, and Claude Code
- [`roc stack byoc add`, `ls`, `drain`, `resume`, `rm`](#roc-stack-byoc) - Enroll and manage BYOC machines (`BYOC=true`, `backend: byoc/<group>`)
- [`roc stack images build`, `ls`, `info`, `rm`](#roc-stack-images) - Build the stack's Lambda MicroVM images from a Dockerfile
- [`roc stack doctor`](#roc-stack-doctor) - Diagnose RunsOn stack health and export troubleshooting info
- [`roc stack logs`](#roc-stack-logs) - Stream all RunsOn application logs from CloudWatch
- [`roc stack migrate check`](#roc-stack-migrate-check) - List what changes on RunsOn v4 for the jobs a v3 stack ran lately
- [`roc stack migrate config`](#roc-stack-migrate-config) - Convert a v3 `.github-private` runs-on.yml into a v4 stack's config

### Other
- [Installation](#installation) - Download and install the CLI
- [Resource Discovery](#resource-discovery) - How the CLI discovers resources
- [Contributing](#contributing) - Ideas for future improvements
- [License](#license) - Project license information

## Installation

### mise

[mise](https://mise.jdx.dev/) installs CLI versions side by side. Pin the exact
version for each stack so `roc` changes automatically when you enter its project
directory:

```bash
mise use --pin 'github:runs-on/cli[bin=roc]@4.0.0-rc.10'
```

Install the latest stable CLI as your global default:

```bash
mise use --global 'github:runs-on/cli[bin=roc]@latest'
```

Run an exact version once without changing your configuration:

```bash
mise x 'github:runs-on/cli[bin=roc]@4.0.0-rc.10' -- roc version
```

### Download Binary

Download the exact CLI version that matches your stack from the
[Releases](https://github.com/runs-on/cli/releases) page.

Example (macOS ARM64):

```bash
curl -Lo ./roc https://github.com/runs-on/cli/releases/download/v4.0.0-rc.10/roc_v4.0.0-rc.10_darwin_arm64
chmod a+x ./roc
xattr -d com.apple.quarantine ./roc
./roc --help
```

Example (Linux AMD64):

```bash
curl -Lo ./roc https://github.com/runs-on/cli/releases/download/v4.0.0-rc.10/roc_v4.0.0-rc.10_linux_amd64
chmod a+x ./roc
./roc --help
```

### GitHub Action

You can use the RunsOn CLI in your GitHub Actions workflows by including it as a step:

```yaml
- uses: runs-on/cli@main
  with:
    version: 'latest'  # Optional: defaults to 'latest'
```

Example workflow:

```yaml
name: Lint RunsOn Config

on:
  pull_request:
    paths:
      - '.github/runs-on.yml'

jobs:
  lint:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6

      - uses: runs-on/cli@main

      - name: Lint runs-on.yml
        run: roc lint .github/runs-on.yml
```

## Resource Discovery

For RunsOn v4, the CLI reads the stack's `/runs-on/<stack>/cli` SSM parameter (no secrets: the sandbox API URL, the resolver function, the log bucket and the roc roles). Without it, the CLI treats the stack as v3, as below.

The CLI loads stack metadata from the standard stack config secret at
`/runs-on/<stack>/stack-config`. For Fleet stacks, it falls back to the Fleet
config secret at `/runs-on/<stack>/fleet-config`. If neither exists, the error
lists the stacks that do have one in the current region (or suggests the only
one), so a mistyped `--stack` or a wrong `AWS_REGION` is easy to spot. That
hint needs `secretsmanager:ListSecrets`; without it, the error omits the list.

That secret provides the stable identifiers needed by the core troubleshooting
commands:

- `JobDiagnosticsResolverFunctionName`
- `IngressURL`
- `ServiceLogGroupName`
- `Ec2InstanceLogGroupArn`

`roc stack doctor` also performs one narrow AWS Resource Groups Tagging API
lookup for the tagged ECS service (`runs-on-stack-name=<stack>`) so it can
check live service health. The CLI no longer relies on the older broad
AppRunner-era discovery fallback.

## Sandboxes (RunsOn v4)

On a RunsOn v4 stack, `roc sandbox` manages sandboxes: EC2 instances, Lambda
MicroVMs, or BYOC guests started on demand for one command or held for a while.
Every sandbox creation picks **either** a named sandbox fleet (`--fleet <name>`)
**or** an ad-hoc flex machine (`--flex 'cpu=4/family=m8a+c8a/image=ubuntu24-full-x64'`,
or machine flags `--runner`, `--image`, `--family` (repeatable), `--cpu`, `--ram`,
`--spot`, `--volume`, `--private`, `--nested-virt`, `--extras efs`). Specifying
both or neither is refused. A flex machine names a `--runner` or a `--family`:
`--cpu` and `--ram` alone are refused ("no instance family").

### `roc sandbox run`

```bash
roc sandbox run --fleet quick -- make test
roc sandbox run --cpu 8 --family m8a --image ubuntu24-full-x64 -e GREETING=hello -- make test
roc sandbox run --flex 'cpu=4/family=m8a+c8a/image=ubuntu24-full-x64' -- make test
```

`roc sandbox run` asks the stack's sandbox API (`POST /v1/sandboxes`) for a
sandbox, prints its URI on stderr, streams the command's stdout and stderr to
stdout, prints a summary line on stderr (`exit 0 · 4m12s · c7a.2xlarge spot ·
runs-on://… ended`) and exits with the command's exit code. The sandbox ends
with the command.

- One argument after `--` runs as a shell script (`roc sandbox run --fleet quick -- 'make && make test'`); several are quoted as words.
- `-e K=V` sets a variable; `-e K` passes roc's own value. The API shows variable names, never values.
- `--timeout 30m` ends the command and deletes the sandbox after that long (exit 124). `--ttl 2h` sets the sandbox's lifetime (with or without `--keep`). `--detach` prints the request's URI and returns.
- `--json` prints one JSON line per output chunk, then a summary line.
- `--keep` leaves the sandbox up after the command (until `--ttl`, 1h by default, or `roc sandbox rm`), for `roc sandbox ssh`, `exec` and `cp`. The command then runs through Run Command, so `-e` values travel in its parameters, which Run Command's history keeps.
- Exit codes: the command's own; 124 on `--timeout` or the sandbox's TTL; 125 when no sandbox could run the command (the reason is printed); 130 on Ctrl-C, which deletes the sandbox; 1 for roc's own errors; 2 for bad flags.

### `roc sandbox new`, `fleets`, `ls`, `rm` & `roc info`

```bash
roc sandbox fleets                                # list available sandbox fleets (and flex status)
roc sandbox new --fleet quick --ttl 2h            # waits until the sandbox runs, prints its URI
roc sandbox new --runner 4cpu-linux-x64 --ttl 2h  # ad-hoc flex sandbox
roc sandbox ls                                    # your open sandboxes
roc sandbox ls --fleet quick --status running     # filter by fleet and/or status
roc sandbox ls --all                              # every API sandbox of the team, with its owner
roc sandbox ls --all --role operator              # every live sandbox of the stack, GitHub runners included
roc info runs-on://us-east-1/runs-on/rq-01jbx4q8zv3m2kfh
roc info https://github.com/OWNER/REPO/actions/runs/RUN/job/JOB --role operator   # a job, and why it still waits
roc info https://claude.ai/code/SESSION --role operator    # the sandboxes a Claude Code session ran on
roc sandbox rm rq-01jbx4q8zv3m2kfh --yes
```

`new`, `fleets`, `ls`, `info` and `rm` print JSON when stdout is not a terminal,
or with `--json`. `rm` ends sandboxes started through the API (`roc sandbox
run`, `roc sandbox new`); a GitHub runner's sandbox ends with its job.

`roc sandbox run` and `roc sandbox new` say why they wait when the stack holds
their launch back (the fleet or flex at its `max_concurrency`, EC2 refusing
launches), and `roc info` shows it for a queued request.

`roc info` on a GitHub job URL shows the job as the stack recorded it
(labels, status, when it was queued), its sandboxes, and, while it is queued
and the stack holds its launch back, a `Waiting` line that says why: EC2
refused the last launches (with EC2's reason and the next try), instances
did not boot, every enrolled BYOC host is busy, or the job's fleet or flex
is at its `max_concurrency`. A job the stack has no record of
gets an error that says what to check: its labels, and the GitHub App's webhook
deliveries. A job that waits for a fleet's runner is recorded once a runner
takes it: `roc stack fleets ls` says what its fleet waits for.

### `roc sandbox ssh`, `exec`, `cp`, `forward`, `extend`

```bash
roc sandbox ssh rq-01jbx4q8zv3m2kfh                      # a root shell
roc sandbox ssh rq-01jbx4q8zv3m2kfh htop                 # one command, with a terminal
roc sandbox exec rq-01jbx4q8zv3m2kfh -- make test        # output streamed, its exit code returned
roc sandbox cp ./build.tar.gz rq-01jbx4q8zv3m2kfh:/tmp/  # either way; one file, up to 5 GB
roc sandbox forward rq-01jbx4q8zv3m2kfh --remote 8080 --local 18080
roc sandbox extend rq-01jbx4q8zv3m2kfh --ttl 2h          # request up to 2h from now
```

`extend` queues the change: the controller caps it at the fleet's (or
Flex's) maximum lifetime, counted from command start, and `roc info`
shows the expiry it set.

The v4 log timeline tags every line with its source. roc filters terminal
controls from that timeline and from `run` and `exec` on a terminal. Redirected
command output, copied files and interactive sessions carry raw bytes.

Sandboxes are reached through AWS Session Manager only: no SSH keys, and no
port opened. `ssh`, `forward` and `connect` use AWS's [Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html), not the aws CLI: roc uses `session-manager-plugin` from your `PATH`, and otherwise downloads AWS's build (pinned version, checked against its checksum) into its own cache folder (`~/.cache/roc` on Linux, `~/Library/Caches/roc` on macOS, `%LocalAppData%\roc` on Windows) the first time it needs it. `exec` and `cp` go through Run Command and
need nothing installed: `exec` streams the output and exits with the
command's code (124 on `--timeout`, 125 when it could not run), and `cp`
moves one file through the stack's bucket (`transfer/`, deleted after a day)
and a presigned URL. A sandbox in a private subnet needs a route to the SSM
endpoints (NAT or VPC endpoints).

### `roc whoami` & `roc vault`

Inside a Claude Code self-hosted session on a RunsOn v4 EC2 sandbox, `roc` is
installed automatically and authenticates to the stack's per-user vault using
the session's Anthropic token and the sandbox's EC2 instance role (laptop
sign-in and enrolled BYOC host guests are not supported yet).

```bash
roc whoami                                         # show signed-in user and stack
roc whoami --json                                  # {"user","email","stack","source":"claude-session"}

echo "$NPM_TOKEN" | roc vault set env/NPM_TOKEN
roc vault set login/codex --file ~/.codex/auth.json
roc vault ls                                       # names, sizes, and update times (never values)
roc vault get env/NPM_TOKEN                        # raw value on stdout
roc vault rm env/NPM_TOKEN

roc vault run codex -- codex exec "fix the build"  # --file login/codex=~/.codex/auth.json --lock
roc vault run agy -- agy --help                    # --file login/agy=~/.gemini/antigravity-cli/antigravity-oauth-token
roc vault run --file login/gh=~/.config/gh/hosts.yml -- gh pr status
```

- Each session exports allowed `env/<VAR>` items and lists their names on
  stderr. `vault set` refuses protected names and the wrapper skips them
  during export. The [vault rules](../docs/v4/SECURITY.md#per-user-vault-claude-code-sessions)
  cover shell startup, Git, language runtimes, certificates, proxies and
  the session's own environment.
- `roc vault set` reads from `--file` or stdin only (never a value flag) and
  refuses items over 350 KiB. An `env/` item drops one trailing newline.
- `roc vault run` restores mapped files with `0600` permissions (`0700` parent
  directories), forwards `SIGINT`/`SIGTERM`, exits with the command's code, and
  saves back any file whose content changed (even on failure or interruption).
  `--lock` holds an exclusive per-item lock renewed every 5 minutes (30-minute
  TTL, waiting up to 20 minutes). While held, `set`, `rm` and save-back
  without the lock fail for that item. If a save fails, the local file is kept and
  written to `<path>.unsaved`; subsequent runs refuse to overwrite until it is
  resolved.

### `roc stack images`

```bash
roc stack images build py ./images/py                  # a Dockerfile and its context; waits for the build
roc stack images build py ./images/py --size 512mb,2gb
roc stack images build py ./images/py --force          # rebuild even when DIR has not changed
roc stack images ls                                    # the built-in image, then yours
roc stack images info py                               # each size's state and version, and why a build failed
roc stack images info built-in                         # the stack's own image (it cannot be removed)
roc stack images rm py --yes
```

Lambda MicroVM workloads use `backend=lambda` with an optional
`size=512mb|1gb|2gb|4gb|8gb` (`2gb` by default) in a job's labels, or a custom
runner in `runs-on.yml` / stack config with `backend: lambda` and `size: 2gb`,
and an optional `image: NAME`. By default they start from the stack's built-in
image (Amazon Linux 2023 with Docker), or from a custom image built with
`roc stack images build NAME DIR`, picked with `image=NAME`
(`runs-on=${{ github.run_id }}/backend=lambda/size=2gb/image=py`). Flex serves
them only with a `lambda` entry in `github.flex.allow` or `sandbox.flex.allow`:
`lambda: ["*"]` for every size, or sizes such as `lambda: [2gb]`. Lambda
MicroVMs do not support Session Manager (`roc sandbox ssh`, `exec`, `cp`,
`forward`).

`DIR` holds a `Dockerfile` at its root, from an apt or dnf based image (Ubuntu,
Debian, Amazon Linux, Fedora), and the files it copies (`.git` left out, up to
256 MiB zipped). The stack appends its own layer (Docker, the runner, the
agent) and builds one image per `--size` (`512mb`, `1gb`, `2gb`, `4gb`, or
`8gb`; 2 GiB a vCPU; `2gb` by default), in a few minutes. Building
again replaces the image; running MicroVMs keep the version they started on. A
failed build is not retried until `DIR` changes unless `--force` is passed; its
logs are in `/runs-on/<stack>/microvm-images`. The stack rebuilds every image
when RunsOn is upgraded. CI jobs run images with their secrets, so only the
stack's operator role builds or deletes them: `roc stack images build` and `rm`
assume it unless `--role` says otherwise. Anyone with the sandbox API's policy
lists them.

### `roc stack config`

```bash
roc stack config get > stack.yml       # the stack's config
roc stack config check stack.yml       # validate a file: no stack, no AWS access
roc stack config apply stack.yml       # validate, save, and wait until the stack runs on it
```

A v4 stack's config is one YAML file: its `images`, its shared `runners`
(hardware templates with `backend: ec2 | lambda | byoc/<group>`, and no IAM
`policies:`), and its product sections (`github`, `sandbox`,
`claude_code`), where fleets, flex rules, `max_concurrency`, schedules, and
IAM `policies:` (from `AssignablePolicies`) live. v4 reads none of it from
GitHub: there is no `.github-private` repository to keep.

EC2 fleets and Flex blocks can set an `egress` block: `security_groups`
(1–5 distinct IDs that replace the default groups) and, on Linux, `proxy`
with an optional `no_proxy` list. Use a credential-free `http://host:port` or
`https://host:port` URL. Both values travel in instance tags. Omit
`allow.lambda` when setting either control on Flex. Lambda and BYOC fleets
cannot use these controls. `check` validates the syntax; a group that is
missing or outside the stack VPC fails the fleet's launches.

```yaml
runners:
  arm-large:
    family: [m8g, c8g]
    cpu: [8, 16]
    image: ubuntu26-full-arm64
  fast-py:
    backend: lambda
    size: 512mb
    image: py
github:
  flex:
    allowed_organizations: [acme, acme-labs]
    allow:
      ec2: ["*"]
  fleets:
    default:
      runner: 2cpu-linux-x64
      max_concurrency: 50
      schedule:
        - name: default
          hot: 2
sandbox:
  fleets:
    quick:
      runner: fast-py
      max_concurrency: 20
```

`roc stack config apply` validates the file, saves it as `config/stack.yml` in
the stack's bucket and waits for the stack's controller, which starts the next
controller on it and hands over (a little over a minute):

- The controller runs on it: roc says so, and names the fleets that do not
  listen for jobs yet, and why (exit 0).
- The controller refuses it (an image it does not know, a product section the
  stack's `Products` leave out), within seconds, or cannot get ready
  on it in two starts, within a few minutes: roc prints why, puts the
  previous config and its S3 metadata back and exits 1. If the file was
  already identical, roc reports the refusal without writing anything.
- Another config is saved over it meanwhile (another `roc stack config apply`,
  Terraform): roc says so and exits 1.
- Neither within `--timeout` (5 minutes): roc exits 124 and leaves the file
  as the stack's config; `roc stack config get` says where it stands.

Jobs keep running across the handover, and the stack is without a controller
for a few seconds of it: new jobs wait that long.
Two applies at once never write over each other: the second one to write
says the config changed, and changes nothing.
`roc stack config check` checks the syntax, alias expansion limits, keys,
`images`, `runners` (including `backend`, `size`, `zone`, `inherit`,
built-in runner names, BYOC and Lambda MicroVM constraints), and `github`,
`sandbox`, and `claude_code` sections (including timezone, schedule windows,
`max_concurrency`, and duplicate GitHub fleet owners), and prints schema
deprecation warnings on stderr; the controller has the last word on what only it
knows (the built-in AMI images, the stack's products, what GitHub and EC2
answer). `apply --no-check` skips roc's own validation, for a roc older than the
stack that does not know a newer key. `-` reads the file from stdin.
`roc stack config get` says on stderr when the stack does not run on the config
it prints.

When the Terraform module's `config` variable is set, Terraform owns the
stack's config: `roc stack config apply` refuses to change it without
`--force`, and the next `terraform apply` puts the module's back. Leave the
variable empty to manage the config with roc (the Terraform module's README
says how to hand an existing one over).
Secrets (the license key, tokens) are not in the config: they are the stack's
SecureString parameters under `/runs-on/<stack>/secrets/`.

`get` and `apply` assume the stack's operator role unless `--role` says
otherwise. `--role config` assumes the stack's role for its config alone, and
`--no-assume-role` uses your credentials as they are. Either way the rights are the
stack's `ConfigOperatorPolicy`: `ssm:GetParameter` on `/runs-on/<stack>/cli`,
`s3:GetObject` and `s3:ListBucket` on `config/*` in the stack's bucket, and
`s3:PutObject` on `config/stack.yml`.

#### Applying the config from a GitHub repository

To keep `stack.yml` in a repository and have a workflow apply it, give the
job a role of its own through GitHub's OIDC provider: a role that trusts
`token.actions.githubusercontent.com` for that repository and branch (or
environment) only, with the stack's `ConfigOperatorPolicyArn` output attached.
No secret is stored anywhere.

```yaml
name: RunsOn config
on:
  pull_request:
    paths: [runs-on/stack.yml]
  push:
    branches: [main]
    paths: [runs-on/stack.yml]

permissions:
  contents: read

jobs:
  check:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: runs-on/cli@main
      - run: roc stack config check runs-on/stack.yml

  apply:
    if: github.event_name == 'push'
    runs-on: ubuntu-latest
    environment: runs-on-config
    concurrency: runs-on-config
    permissions:
      contents: read
      id-token: write
    steps:
      - uses: actions/checkout@v5
      - uses: aws-actions/configure-aws-credentials@v5
        with:
          role-to-assume: arn:aws:iam::123456789012:role/runs-on-config
          aws-region: eu-west-1
          role-session-name: config-${{ github.run_id }}
          role-duration-seconds: 900
      - uses: runs-on/cli@main
      - run: roc stack config apply runs-on/stack.yml --stack runs-on-v4 --no-assume-role
```

Writing the config is a lot of power: it names the images, `preinstall`
scripts, and assignable IAM policies of workloads the stack runs. So name one
repository in the role's trust policy, never a wildcard, and one branch or
environment:

```json
{
  "Effect": "Allow",
  "Principal": { "Federated": "arn:aws:iam::123456789012:oidc-provider/token.actions.githubusercontent.com" },
  "Action": "sts:AssumeRoleWithWebIdentity",
  "Condition": {
    "StringEquals": {
      "token.actions.githubusercontent.com:aud": "sts.amazonaws.com",
      "token.actions.githubusercontent.com:sub": "repo:ORG/REPO:environment:runs-on-config"
    }
  }
}
```

With an `environment`, restrict it to the default branch and add reviewers;
without one, the subject is `repo:ORG/REPO:ref:refs/heads/main`. Pull requests
and other repositories get another subject and are refused by AWS. A job on
`ubuntu-latest` (or a built-in RunsOn runner) cannot be locked out by the
config it applies. `apply` fails the job, and puts the previous config back,
when the controller refuses the file.

### `roc stack secrets`

List, set and unset a RunsOn v4 stack's SSM Parameter Store `SecureString` secrets under `/runs-on/<stack>/secrets/`. Secret values are never stored in Terraform state and never printed by `roc` (listing uses `ssm:DescribeParameters` metadata only). The controller reloads SSM parameters every minute.

```bash
# List expected and configured secrets (status + last updated, never values)
roc stack secrets --stack runs-on-v4
roc stack secrets list --stack runs-on-v4 --json

# Set a secret (hidden TTY prompt, piped stdin, or --from-env)
roc stack secrets set license --stack runs-on-v4
printf '%s' "$RUNS_ON_LICENSE" | roc stack secrets set license --stdin --stack runs-on-v4
roc stack secrets set github/enterprise-pat --from-env GITHUB_ENTERPRISE_PAT --stack runs-on-v4
roc stack secrets set claude_code/my-fleet/environment-key --stack runs-on-v4

# Delete a secret
roc stack secrets unset github/enterprise-pat --stack runs-on-v4
```

Supported names (aliases in parentheses): `keys/license` (`license`), `github/enterprise-pat` (`enterprise-pat`), `github/stepsecurity-api-key` (`stepsecurity-api-key`), and `claude_code/<fleet>/environment-key`.

### `roc stack fleets`

```bash
roc stack fleets ls                       # every fleet across github, sandbox, and claude_code
roc stack fleets ls --product github      # filter by product (github, sandbox, claude_code)
roc stack fleets ls --json
```

Lists the fleets of a v4 stack's config (`roc stack config`), as the controller
published them to `CTL#fleets`. Each row shows the fleet's product, name,
runner, backend(s), state (`starting`, `listening`, `failing`, `broken`,
`retired`), queued count, active/standby counts, and `max_concurrency`. Under
the table, roc says why for each fleet that is not simply listening (GitHub's
answer, the config's error, the deletion date), and why a fleet's launches are
held back (EC2 refusals, busy BYOC hosts, a limit). Operator role, as
`roc stack byoc`. For sandbox users, `roc sandbox fleets` lists sandbox fleets
alone via `GET /v1/fleets`.

### `roc stack byoc`

```bash
roc stack byoc add mini-1 --group mac-arm64     # prints a one-time token, valid for an hour
roc stack byoc ls                               # state, group, slots, vCPUs and memory in use, platforms
roc stack byoc drain mini-1                     # no new jobs; running ones finish
roc stack byoc resume mini-1
roc stack byoc rm mini-1 --yes                  # revoked for good; withdraws an unused invitation too
```

A stack with `BYOC=true` runs runners with `backend: byoc/<group>` on machines
you own (jobs wait for a free slot: there is no fallback to EC2), each
running `runs-on-hostd`. `roc stack byoc add` invites one into `--group <group>`
and prints its token; on the machine, as root, `runs-on-hostd enroll <token>`
then `runs-on-hostd install` (`-driver firecracker` for a microVM per job on
Linux with KVM, `-driver vz -image <Tart image>` for a macOS VM per job on a
Mac). The token works once, within its hour: hand it over as a password. Hosts
are named by id or name. `ls` shows each host's state: `enrolled` (not started
yet), `ready`, `draining`, `silent` (not heard from for 90 seconds: no new job,
its running jobs go on), `lost` (not heard from for 15 minutes: its jobs were
ended; it takes jobs again once it reports) or `expired` (its certificate ran
out while it was off: enroll it again; listed for 14 days or until `rm`). `rm`
refuses the host at once, deletes its command queue, puts its certificates on
the stack's revocation list and ends its jobs. Every `roc stack byoc` command
assumes the stack's operator role unless `--role` says otherwise; `drain`,
`resume` and `rm` wait for the controller to carry them out (up to a minute).
Only one order per host can be pending.

### Sandbox URIs and roles

Every sandbox and sandbox request has a URI,
`runs-on://<region>/<stack>/<id>`, with an `sb-…` (sandbox) or `rq-…`
(request) id: `roc sandbox run` and `roc sandbox new` print it, a v4 GitHub
job's log shows it on its first line (`RunsOn sandbox: runs-on://…`), and a
sandbox has it as `RUNS_ON_SANDBOX_URI`. `roc info`, `roc sandbox rm` and
`roc logs` take a URI, or a bare id on `--stack` in the current region;
`roc info`, `roc logs` and `roc connect` take a GitHub job URL or a Claude Code
session's URL (`https://claude.ai/code/…`) too.

A v4 stack creates four roles for roc, which your AWS credentials assume with
`--role` (or an AWS profile with `role_arn`); `--no-assume-role` assumes none, where
a command would assume the operator's by itself:

- `--role sandboxes`: the sandbox API's commands (`roc sandbox run`, `new`, `fleets`, `ls`, `rm`, `extend`, plus `roc info` on `rq-` ids), and `logs`, `ssh`, `exec`, `cp` and `forward` on API sandboxes.
- `--role config`: `roc stack config get` and `apply`, and nothing else.
- `--role logs`: `roc logs` (any job URL, session URL or sandbox, `--full` and `--include console` included), `roc stack logs` and `roc info`, and nothing else: no shell, exec or change. For IAM users and permission sets, the stack's `LogsReaderPolicyArn` output holds the same rights, and roc uses your credentials as they are when `--role` is not given.
- `--role operator`: everything, GitHub runners, job URLs and Claude Code sessions included (`roc sandbox ls --all`, `roc stack fleets ls`, `roc stack byoc`, `roc stack images build|rm`, `logs JOB_URL`, `logs SESSION_URL`, `ssh` and `exec` on a runner, `connect`, `interrupt`), and the stack commands (`stack doctor`, `stack logs`).

When roc assumes a stack role, it names the session `roc-<caller>`, with
the caller name from STS. The caller needs `ssm:GetParameter` on
`/runs-on/<stack>/cli`, which roc reads with the caller's own credentials to
find the role, and `sts:AssumeRole` on the role.

### v3 commands on a v4 stack

- `roc connect` and `roc interrupt` take a sandbox URI or id as well as a job URL. On a job, `connect` opens the same shell as on v3 (`/home/runner` as root); `--watch` (`--wait` for `interrupt`) waits while the sandbox launches.
- `roc interrupt` runs FIS as the stack's own interrupt role, which can only interrupt the stack's instances: the operator role needs no IAM rights of its own.
- `roc stack logs` streams the controller's log.
- `roc stack doctor` checks the controller's ECS service, the stack's CloudWatch alarms (any firing fails the check; 0 alarms warns when `CloudWatchAlarms=false`), the resolver and the sandbox API, then exports `checks.json` and the controller's log as a zip.
- `roc logs --full` exports `timeline.log` (what `roc logs` prints, with the console), `diagnostics/resolver.json` (the sandbox and request records) and `sandboxes/<id>/` (every S3 log chunk as shipped: `agent/`, `output/`, `exec/`).

## Core Commands

### `roc connect`

Connect to the instance running a specific job via SSM, by pasting the GitHub Actions job URL.

This feature needs the [AWS Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html), not the aws CLI. `roc connect` uses `session-manager-plugin` from your `PATH`, or installs AWS's build in its own cache folder (see "Sandboxes"), before looking up the job, so a failed install stops it at once, even with `--watch`.

`roc connect` works on macOS, Linux and Windows. On Windows, it runs the plugin as a child process attached to the console, so Ctrl-C goes to the remote shell instead of ending `roc`.

`roc connect` finds the job's instance through the stack's job diagnostics resolver Lambda, so your AWS credentials need `lambda:InvokeFunction` on it. The CLI and stack versions must match; if the resolver is missing from stack config, the command reports a version mismatch.

```
Usage:
  roc connect JOB_URL [flags]

Flags:
  -h, --help    help for connect
      --watch   Wait for instance ID if not found

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

Example:

```bash
AWS_PROFILE=runs-on-admin roc connect https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899
```

### `roc logs`

Fetch RunsOn server and instance logs for a specific GitHub Actions job URL. Use the `--include` flag to specify additional streamed log types, or `--full` to export a complete diagnostic archive.

On a RunsOn v4 stack, `roc logs` also takes a sandbox URI or id, and a job URL resolves to the job's sandboxes. It shows one timeline: the sandbox's lifecycle (requested, launched, assigned, ended and why), the controller's lines about it, the agent's own log (read from S3 `agent/` chunks first, falling back to CloudWatch `<instance>/agent` for older sandboxes) and, for `roc sandbox run` and API sandboxes, the command's output; `--include console` adds the EC2 console (for Lambda MicroVMs, it points to `/runs-on/<stack>/sandboxes/microvms`). `--watch` follows until the sandbox ends. A Claude Code session's URL (`https://claude.ai/code/…`, as the Claude apps show it) resolves to every sandbox the session ran on, newest last: a session let go while idle resumes on a new one. Logs and job records are kept 7 days. `--full` exports them as a zip (see "v3 commands on a v4 stack").

```
Usage:
  roc logs JOB_URL|SESSION_URL|SANDBOX [flags]

Flags:
  -f, --format string         Output format: long (default) or short (default "long")
      --full                  Export full diagnostic archive for the job
  -h, --help                  help for logs
      --include strings       Include additional log types: 'run' (all logs from entire run), 'console' (EC2 instance console logs)
      --no-color              Disable color output for streamed logs (also off when stdout is not a terminal or NO_COLOR is set)
  -w, --watch string[="5s"]   Watch for new logs with optional interval (e.g. --watch 2s)

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

Examples:

```bash
# Fetch logs for a specific job (default behavior)
AWS_PROFILE=runs-on-admin roc logs https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --watch

# Fetch all application logs for a run (all jobs in the run)
AWS_PROFILE=runs-on-admin roc logs https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --include=run --watch

# Fetch EC2 instance console logs
AWS_PROFILE=runs-on-admin roc logs https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --include=console

# Fetch both run logs and console logs
AWS_PROFILE=runs-on-admin roc logs https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --include=run,console --watch

# Export a diagnostic archive for a job
AWS_PROFILE=runs-on-admin roc logs https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --full
```

`roc logs` first invokes the stack's job diagnostics resolver Lambda. The CLI and stack versions must match; if the resolver is missing from stack config, the command reports a version mismatch. The resolver returns the detected product (`flex` or `fleet`), local job/claim correlation, durable spot-interruption evidence, and GitHub workflow job/run details. `--full` also requests webhook delivery metadata when available.

With `--watch`, `roc logs` refreshes the job's instances from the resolver every watch interval until the job's local record reports completion. Repeat polls reuse the GitHub details from the first response, so the resolver reads only the local job or claim record. Fleet is the exception: it asks GitHub for the job again until GitHub reports a runner, because it matches claims by runner.

For Fleet stacks, if the resolver cannot fetch GitHub workflow job details and local claim data is ambiguous, `roc logs` tries the local GitHub CLI (`gh`) as a fallback. Install `gh` and run `gh auth login` with repository Actions read access to enable that fallback.

`roc logs` fetches RunsOn server logs by workflow run ID. By default, it filters those lines locally to the selected job URL and its resolved job and instance identifiers. Use `--include=run` to show every server log line for the run.

Streamed logs are colored only when stdout is a terminal, so piped or redirected output is plain text. Color is also off when the [`NO_COLOR`](https://no-color.org) environment variable is set to a non-empty value, or with `--no-color`.

When a log source cannot be read, for example when `logs:FilterLogEvents` is denied or, with `--include=console`, `ec2:GetConsoleOutput` fails, `roc logs` prints `Warning: cannot read <source> logs: <error>` on stderr. `<source>` is `application`, `instance <instance-id>` or `console`; a console failure for one instance does not skip the job's other instances, and each such line starts with `instance <instance-id>:`. Each error is reported once per source, ignoring the per-request ID in AWS errors.

Without `--watch`, the command still prints every line it collected, then exits with status 1 and an error such as `1 log source failed; output is incomplete`. With `--watch`, a failure only warns: a CloudWatch source (`application` or `instance <instance-id>`) is retried every interval, while console output is read once. A workflow run ID that is not known yet, or a job with no instance yet, is not a failure; `--debug` shows it.

`--full` writes a `roc-logs-<job_id>-<timestamp>.zip` archive instead of streaming to stdout. The time window starts five minutes before the job and ends ten minutes after it. The archive contains:

- `manifest.json`: the stack, job, run, time window, attempted instances and any artifact errors
- `diagnostics/resolver.json`: the resolver response
- `diagnostics/local-record.json`: the local job (Flex) or claim (Fleet) record
- `server/ecs.jsonl`: all RunsOn server logs for the window
- `server/run-<run_id>.jsonl` and `server/job-<job_id>.jsonl`: the run-scoped server logs and the client-filtered job subset
- `instances/<instance_id>/`: `cloudtrail.json`, `console.log`, `agent.jsonl` and, when available, `metrics.jsonl` for each attempted instance
- `instances/<instance_id>/telemetry/`: the instance's telemetry capture (`traces.jsonl`, `logs.jsonl`, `metrics.jsonl` and any rotated segments), when the stack records its runner role ID

An artifact that cannot be fetched is replaced by a `<name>.error.json` file next to where it would be, and the command exits nonzero after writing the archive.

Fetching metrics requires `s3:ListBucket` on the stack's cache bucket and `s3:GetObject` on its `cache/metrics/v1/` and `telemetry/` prefixes. A missing metrics file is ignored, but an S3 lookup or download failure is recorded as an artifact error.

`--full` cannot be combined with `--watch`. The job-specific `roc logs` command does not accept `--since`; use `roc stack logs --since ...` for stack-wide log streaming.

With `--debug`, `roc logs` also reports the full resolver diagnostics before streaming logs.

### `roc interrupt`

Trigger a spot interruption on the instance running a specific job, simulating a spot instance interruption for testing purposes.

This command uses AWS Fault Injection Simulator (FIS) to send a spot interruption notification to the running instance.

```
Usage:
  roc interrupt JOB_URL [flags]

Flags:
      --delay duration   Delay before interruption (e.g., 2m, 30s) (default 5s)
  -h, --help             help for interrupt
  -w, --wait             Wait for instance ID if not found

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

**Requirements:**
- The target instance must be a running spot instance
- AWS FIS service must be available in your region
- AWS credentials with `lambda:InvokeFunction` on the stack's job diagnostics resolver, which finds the job's instance. The CLI and stack versions must match.
- AWS credentials with `fis:ListExperimentTemplates`, `fis:CreateExperimentTemplate`, `fis:StartExperiment`, `fis:GetExperiment`, `fis:DeleteExperimentTemplate`, `ec2:DescribeInstances`, and `iam:GetRole` and `iam:PassRole` on the `aws-fis-itn` role. The first run, while that role does not exist yet, also needs `iam:CreateRole` and `iam:PutRolePolicy`.

**How it works:**
1. Validates the instance is a running spot instance
2. Creates an IAM role for FIS if it doesn't exist
3. Creates and starts a FIS experiment to send the interruption
4. Prints the experiment's progress until EC2 is due to interrupt the instance
5. Deletes the experiment template when the command completes or is interrupted

Example:

```bash
AWS_PROFILE=runs-on-admin roc interrupt https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899
```

```bash
# Wait for instance if job hasn't started yet
AWS_PROFILE=runs-on-admin roc interrupt https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --wait

# Custom delay before interruption (default is 5 seconds)
AWS_PROFILE=runs-on-admin roc interrupt https://github.com/runs-on/runs-on/actions/runs/12415485296/job/34661958899 --delay 30s
```

Output (`--debug` adds pre-flight details):

```
Found instance i-0123456789abcdef0 for job 34661958899
Triggering spot interruption on instance i-0123456789abcdef0 with 5s delay in region us-east-1...
Started FIS experiment: EXPabcdef1234567890
FIS experiment initiating
Interruption notice due in 5s
FIS experiment running
Spot interruption notice sent
Waiting 2m0s for the instance shutdown
Spot instance shutdown sent
Spot interruption completed for instance i-0123456789abcdef0
```

Once `roc` starts creating FIS resources, the first Ctrl-C (or SIGTERM) stops watching and deletes the experiment template; a second one ends `roc` at once. If the experiment has not started yet, nothing is started. If it is running but has not sent the notice yet, `roc` prints the `aws fis stop-experiment --id <id> --region <region>` command to stop it; once the notice is sent, stopping the experiment does not undo it, and `roc` prints about when EC2 interrupts the instance instead. Either way it exits with status 1.

### `roc cleanup`

Delete everything the RunsOn stack cached for the ref a job ran on: classic cache objects (`cache/v1/<org>/<repo>/<ref>/...`), isolated cache objects (`scoped-cache/<ownerID>/<repoID>/<scope>/...`, or `scoped-cache/0/<repoID>/<scope>/...` on GHE.com, whose runtime tokens carry no owner ID), and sticky-disk EBS snapshots (tagged for the repo and branch scope).

The refs are resolved from the job's workflow run: pull-request runs clean each associated pull request's `refs/pull/N/merge` scope; other runs clean the head ref as both a branch and a tag (the runs API records only the short name, and everything deleted is re-creatable cache data — the plan is shown for confirmation first). Repo-wide user caches under `cache/repo/<org>/<repo>` are not touched (they are not scoped to a ref).

```
Usage:
  roc cleanup JOB_URL [flags]

Flags:
      --dry-run                  list what would be deleted without deleting anything
  -h, --help                     help for cleanup
      --include-default-branch   also delete caches and snapshots for the repository default branch
      --yes                      skip the confirmation prompt

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

**Requirements:**
- The GitHub CLI (`gh`) authenticated with repository read access (job metadata)
- AWS credentials with `secretsmanager:GetSecretValue` on the stack config secret (`/runs-on/<stack>/stack-config`, or `/runs-on/<stack>/fleet-config` for Fleet stacks) — the command discovers the cache bucket and resolver from it before doing anything else
- AWS credentials with `lambda:InvokeFunction` on the stack's job diagnostics resolver — before planning anything, the command validates that the job actually ran on the selected stack
- AWS credentials with S3 `ListBucket`/`DeleteObject` on the stack cache bucket and EC2 `DescribeSnapshots`/`DeleteSnapshot`. Deletes are key-level: on buckets with versioning enabled, the stack's lifecycle rules expire noncurrent versions and stray delete markers within a day.

Example:

```bash
# Show what would be deleted for the job's ref
AWS_PROFILE=runs-on-admin roc cleanup https://github.com/acme/widgets/actions/runs/12415485296/job/34661958899 --dry-run

# Delete the ref's caches and snapshots, plus the default branch lineage
AWS_PROFILE=runs-on-admin roc cleanup https://github.com/acme/widgets/actions/runs/12415485296/job/34661958899 --include-default-branch --yes
```

### `roc lint`

Validate and lint runs-on.yml configuration files. This command validates your configuration files against the RunsOn schema, checking for syntax errors, invalid values, missing required fields, and schema violations.

When no file path is provided, the command recursively searches for all `runs-on.yml` files in the current directory and subdirectories. It skips `.git` and `node_modules` directories; other hidden directories such as `.github` are still searched.

```
Usage:
  roc lint [flags] [file]

Flags:
      --format string   Output format: text, json, or sarif (default "text")
      --stdin          Read configuration from stdin
  -h, --help           help for lint

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

**What it validates:**
- YAML syntax errors
- Schema validation for all top-level fields (`_extends`, `runners`, `images`, `pools`, `admins`)
- Required fields and valid value types
- Pool configuration (name pattern, schedule values, runner references)
- Runner specifications (CPU, RAM, family, spot values, etc.)
- Image specifications (AMI IDs, platform, architecture, etc.)
- Custom fields are allowed (e.g., `x-defaults` for YAML anchors)

**Output formats:**
- `text` (default): Human-readable output with file status and diagnostics
- `json`: Structured JSON output for CI/CD integration
- `sarif`: SARIF format for GitHub Code Scanning and other tools

Examples:

```bash
# Lint a specific configuration file
roc lint .github/runs-on.yml

# Lint all runs-on.yml files recursively (no arguments)
roc lint

# Lint from stdin
cat runs-on.yml | roc lint --stdin

# Lint with JSON output for CI/CD pipelines
roc lint config/runs-on.yml --format json

# Lint with SARIF output for GitHub Code Scanning
roc lint .github/runs-on.yml --format sarif
```

**Integration with CI/CD:**

The command exits with a non-zero status code when validation errors are found:

```bash
# Exit code 0 for valid config, 1 for invalid
if roc lint runs-on.yml --format json > validation-report.json; then
  echo "Configuration is valid!"
else
  echo "Configuration validation failed. See validation-report.json for details."
  exit 1
fi
```

**Pre-commit hook:**

You can use `roc lint` as a pre-commit hook to automatically validate `runs-on.yml` files before committing. First, install [pre-commit](https://pre-commit.com/):

```bash
pip install pre-commit
```

Then add the hook to your `.pre-commit-config.yaml`:

```yaml
repos:
  - repo: https://github.com/runs-on/cli
    rev: v4.0.0-rc.10  # Use the latest release tag
    hooks:
      - id: roc-lint
```

Finally, install the git hook scripts:

```bash
pre-commit install
```

Now `roc lint` will automatically run on staged `runs-on.yml` files before each commit. The commit will be blocked if validation errors are found.

## Stack Management

### `roc stack doctor`

Diagnose RunsOn stack health and export troubleshooting information.

This command performs comprehensive health checks on your RunsOn stack:
- Checks ECS service health
- Tests endpoint accessibility for Flex stacks
- Validates service readiness for Flex stacks
- Fetches application logs

Results are exported as a timestamped ZIP file containing checks.json and logs. Each check's `status` in checks.json is `pass`, `fail` or `skip`; the terminal shows them as ✅, ❌ and ⏭️. The command exits non-zero when any check fails, after exporting the ZIP file, and prints the failed checks on stderr (for example `1 check failed: Service readiness`). Skipped checks, such as the endpoint and readiness checks on Fleet stacks, are not failures.

```
Usage:
  roc stack doctor [flags]

Flags:
  -h, --help           help for doctor
      --since string   Fetch logs since duration (e.g. 30m, 2h, 24h) (default "24h")

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

Example:

```bash
AWS_PROFILE=runs-on-admin roc stack doctor --since 2h
```

Output:

```
Checking service (https://us-east-1.console.aws.amazon.com/ecs/v2/clusters/runs-on-preview-v3/services/flexd/configuration/overview)... ✅ (status: RUNNING (1/1 tasks))
Checking service endpoint (https://example.execute-api.us-east-1.amazonaws.com/prod)... ✅
Checking service readiness... ✅ (app_tag: v3.3.3)
Fetching application logs (since 24h0m0s)... ✅ (5419 lines)

Full results exported to: /Users/crohr/dev/runs-on/cli/roc-doctor-2025-06-20-12-40-29.zip
```

### `roc stack logs`

Stream all RunsOn application logs from CloudWatch log streams.

This command streams all application logs from the RunsOn service, not filtered by specific jobs. Use this to monitor overall service activity and troubleshoot system-wide issues.

Color and read failures work as for [`roc logs`](#roc-logs): output is colored only on a terminal without `NO_COLOR`, a log group that cannot be read prints `Warning: cannot read application logs: <error>` on stderr, and without `--watch` the command then exits with status 1.

```
Usage:
  roc stack logs [flags]

Flags:
  -f, --format string         Output format: long (default) or short (default "long")
  -h, --help                  help for logs
      --no-color              Disable color output for streamed logs (also off when stdout is not a terminal or NO_COLOR is set)
  -s, --since string          Show logs since duration (e.g. 30m, 2h) (default "2h")
  -w, --watch string[="5s"]   Watch for new logs with optional interval (e.g. --watch 2s)

Global Flags:
  -d, --debug          Enable debug output
      --stack string   Stack name (default "runs-on")
```

Examples:

```bash
# Stream last 2 hours of application logs (default)
AWS_PROFILE=runs-on-admin roc stack logs

# Stream last 24 hours of logs
AWS_PROFILE=runs-on-admin roc stack logs --since 24h

# Stream logs with watch mode (refreshes every 5 seconds)
AWS_PROFILE=runs-on-admin roc stack logs --watch

# Stream logs with custom watch interval
AWS_PROFILE=runs-on-admin roc stack logs --watch 10s

# Stream logs in short format without color
AWS_PROFILE=runs-on-admin roc stack logs --format short --no-color
```

### `roc stack migrate check`

List what changes on RunsOn v4 for the jobs a v3 Flex stack ran lately, before you deploy anything: run it against the v3 stack. It changes nothing, and needs no v4 stack.

It reads the stack's application log with two CloudWatch Logs Insights queries (what the stack launched for each job, and the jobs that named a pool) and applies the rules of the [migration guide](https://runs-on.com/docs/maintenance/v4-migration/) that a job's labels and resolved runner can tell:

- **Fails on v4**: pool jobs using `pool=`, which fail fast on v4 until updated to the pool's exact scale-set label (`runs-on/fleet=<pool>/env=<env>`).
- **Changes on v4**: jobs that name no image and ran v3's default Ubuntu 24, which v4 runs on Ubuntu 26.
- **Note**: jobs with `ssh=true`, or that ran with SSH open: v4 has no SSH, only `roc connect`.

Each finding counts its jobs and repositories and lists them per repository with one job's URL, the most jobs first (15 lines in text; `--format json` has them all). The report ends with what a log cannot tell (`_extends` and the `.github-private` config, boost apps, egress IPs, IAM names), which the guide covers. On a v3 Fleet stack it only says that the pools' labels do not change. The exit status is 0 whatever it finds.

It needs `secretsmanager:GetSecretValue` on the stack's config secret, and `logs:StartQuery` and `logs:GetQueryResults` on the stack's application log group. AWS bills Logs Insights per GB scanned ($0.005 in most regions): `--debug` prints how much a run scanned. Counts are of distinct jobs, which Logs Insights estimates above a few thousand.

```
Usage:
  roc stack migrate check [flags]

Flags:
  -f, --format string   Output format: text or json (default "text")
  -h, --help            help for check
  -s, --since string    How far back to read the stack's jobs (e.g. 24h, 7d, 30d) (default "7d")

Global Flags:
  -d, --debug           Enable debug output
      --region string   AWS region (default: your AWS configuration's)
      --no-assume-role  v4 stacks: use your credentials as they are, where a command assumes the stack's operator role by itself (a CI job whose own role holds the rights)
      --role string     v4 stacks: assume one of the stack's roc roles: operator, sandboxes or config
      --stack string    CloudFormation stack name (default "runs-on")
```

Examples:

```bash
# What changes for the jobs of the last 7 days
AWS_PROFILE=runs-on-admin roc stack migrate check --stack runs-on

# A month of jobs, as JSON
AWS_PROFILE=runs-on-admin roc stack migrate check --stack runs-on --since 30d --format json
```

### `roc stack migrate config`

Convert the `runs-on.yml` of a v3 organization's `.github-private` repository (its pools, and the runners and images every repository extends) into a v4 stack's config, printed on stdout. v4 reads none of it from GitHub: the config is the stack's, set with the Terraform module's `config` variable or with [`roc stack config apply`](#roc-stack-config). It reads no stack and needs no AWS access.

- `runners` and `images` are kept as they are (anchors expanded): v4 jobs and fleets name them, and a repository's own `.github/runs-on.yml` still adds to them or overrides them by name.
- `github.flex` is set to serve every EC2 instance type and Lambda size, as a new stack's default config does (v3 served any `runs-on` label). Narrow its `allow` to change that.
- Pools of `--env` (default `production`, which a v3 pool without an env is) are converted into `github.fleets` entries, keeping their runner, timezone, schedule and runner group. Their env is the v4 stack's `Env`; pools of another env belong to another stack.
- `_extends` and `admins` are left out: v4 has neither.

What is left out is listed on stderr. The exit status is 1 when the result is not a valid config yet (`roc stack config check`), with what is wrong. `roc stack config apply` replaces the stack's whole config: when the stack also serves `sandbox` or `claude_code`, merge the result into its config first.

```bash
roc stack migrate config .github-private/.github/runs-on.yml > stack.yml
roc stack config apply stack.yml --stack runs-on-v4
```

## Contributing

Contributions are welcome! Ideas of future improvements:

* `roc stack pause|resume` - set RunsOn in maintenance mode (queue incoming jobs, but don't start them), to perform an upgrade.
* `roc stack upgrade` - upgrade RunsOn stack to the latest version.
* `roc cache [list|clear]` - list or clear cached data for a specific repository.
* `roc validate path/to/runs-on.yml` - validate the RunsOn repository configuration file.

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.
