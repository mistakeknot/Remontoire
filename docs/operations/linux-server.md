# Linux Server Operations

Remontoire runs on the Linux development server as the service user `<user>`.
The systemd user timer starts one proposal cycle per day. A scheduled cycle may
observe, rank, and create at most one deduplicated P4 experiment; it cannot
approve execution or land production changes.

## Installed Layout

| Artifact | Path |
| --- | --- |
| Binary | `~/.local/bin/remontoire` |
| Operator config | `~/.config/remontoire/config.json` |
| Schemas | `~/.local/share/remontoire/schemas/` |
| Cycle evidence | `~/.local/state/remontoire/cycles/` |
| Codex runtime home | `~/.local/state/remontoire/codex/` |
| Experiment worktrees | `~/projects/.worktrees/remontoire/` |
| User units | `~/.config/systemd/user/remontoire.{service,timer}` |

The config contains paths and backend choices only. Do not add credentials to
the config or unit.

## Backends

`judge_backend` and `reviewer_backend` each take `codex`, `claude` or `t3`, and
the two must differ.

### Direct CLI (`codex`, `claude`)

The Codex backend runs `codex exec` once, with the prompt on stdin. It does not
use BB or its Account Pooler, so the calls count against the account signed in at
`~/.codex/auth.json`. The backend does not retry a failed call. New cycle
records carry `direct` transport. Older records that carry `pooled`,
`pool-unconfirmed` or `direct-fallback` still decode and replay.

The proposal unit keeps a dedicated writable Codex runtime home and binds only
`~/.codex/auth.json` into it. That one file remains writable so Codex can persist
token refreshes; the rest of `~/.codex` stays read-only. Claude uses the service
user's existing session during manual approved execution or review.

### Native T3 (`t3`)

The `t3` backend starts one T3 Code thread per call with `t3 thread start --wait
--json`, with the prompt on stdin. Cycle records carry `t3-native` transport. To
select it, set these fields in the operator config, together with `t3` as the
judge or reviewer backend:

```json
{
  "t3_provider": "claudeAgent",
  "t3_model": "claude-opus-5-5"
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `t3_provider` | yes | T3 provider instance ID |
| `t3_model` | yes | Model slug; `gpt-6.2*` is rejected |
| `t3_options` | no | List of `key=value` model options |
| `t3_binary` | no | Defaults to `t3` on `PATH` |
| `t3_base_dir` | no | Clean absolute path of the T3 base directory |

The provider, the model and option keys must not start with `-`. The judge and
the reviewer must come from different labs, so `t3` with an OpenAI or Codex
provider or model cannot be paired with `codex`, and `t3` with a Claude or
Anthropic provider or model cannot be paired with `claude`. A selection whose
provider and model name different labs, such as `claudeAgent` with `gpt-6.3`, is
rejected.

Know these limits before selecting it (T3 CLI 0.1.17):

- The thread runs in the root folder of the T3 project that contains the
  requested directory, not in that directory. Review requests `project_dir`,
  because the material does not depend on the worktree. The CLI has no sandbox,
  approval or tool flags, so judgment and review are asked, not forced, to stay
  read-only.
- T3 rejects a message over 120,000 characters. When the prompt would exceed
  100,000 bytes, the sanitized observation or review material is written to a
  `0600` `.remontoire-t3-*.json` file in the cycle directory, and the prompt
  names the file with its size and SHA-256. The file is removed when the CLI
  returns. The thread must be allowed to read it, outside its project root. A
  killed Remontoire process can leave the file behind, and a thread still running
  after the CLI returns can no longer read it.
- By default T3 rejects an `--output-schema` that uses the regular-expression
  keyword `pattern`, or that is over 32,000 characters. When a schema uses
  `pattern`, `t3` passes a temporary copy without it, staged in the cycle
  directory and removed when the CLI returns. The 64-hex digest pattern becomes
  `minLength` and `maxLength` 64, and Remontoire itself still checks each digest
  against the value it recorded: review `contract_hash` and judgment evidence
  after the run, review evidence at compounding. The files in `schemas/` do not
  change. A schema that uses `patternProperties` is refused.
- `t3` does not execute. It cannot be confined to an isolated worktree, so it is
  not registered as an executor and its execution call always fails.
- Interrupting Remontoire stops the waiting CLI, not the T3 thread. Stop the
  thread in T3.
- Token usage and cost are not reported, so they stay unknown in the records.
- A full `t3` cycle has not been verified under the proposal unit's sandbox. Run
  a separately approved canary before scheduling it.

A scheduled `t3` cycle runs under `ProtectHome=read-only`, so the service unit
lists these optional entries in `ReadWritePaths`, under `~/.t3/userdata`:
`secrets`, `statev2.sqlite`, `statev2.sqlite-wal` and `statev2.sqlite-shm`. The
T3 CLI needs them to secure its secrets directory and to mint and revoke its
ephemeral MCP client session. These grants cover the whole secrets directory and
the whole database, not only the session, and they apply whichever backend is
selected. The rest of `~/.t3/userdata` stays read-only, and the `-` prefix lets
a host without T3 ignore the entries.

SQLite cannot create a missing `-wal` or `-shm` file in the read-only directory,
so the T3 server must already be running when the cycle starts. The entries
cover the default base directory only. If `t3_base_dir` points elsewhere, add
the matching paths in a systemd drop-in.

## Install Without Activation

Use the pushed `main` revision. Source moves between the Mac and the server through
GitHub, not Mutagen.

```bash
mkdir -p ~/projects/Sylveste/os
git clone https://github.com/mistakeknot/Remontoire.git ~/projects/Sylveste/os/Remontoire
cd ~/projects/Sylveste/os/Remontoire
git pull --ff-only
scripts/install.sh --check
scripts/install.sh --no-enable
```

Skip the clone command when the checkout already exists. Do not initialize a
separate Beads tracker in the repository; Remontoire uses the canonical tracker
from `~/projects`.

The installer resolves dependency binaries to absolute paths, builds
Remontoire when `--binary` is not supplied, preserves an existing config, and
reloads the user systemd manager. Use `--force-config` only after reviewing the
replacement paths.

On reinstall, the preserved config remains authoritative: the installer reads
its project, artifact, and worktree paths with `jq` before regenerating
the sandboxed unit. A plain install never enables the timer; activation requires
either `--enable` or the explicit `systemctl` command below.

## Preflight

Run every check before the first service invocation:

```bash
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" doctor --json
test -r "$HOME/.codex/auth.json" && test -w "$HOME/.codex/auth.json"
systemd-analyze verify ~/.config/systemd/user/remontoire.service ~/.config/systemd/user/remontoire.timer
systemctl --user status remontoire.timer --no-pager
systemctl --user is-enabled remontoire.timer
```

Before the canary, `is-enabled` must report `disabled`, and no
`remontoire.service` process should be active.

The proposal unit waits up to five minutes for external DNS before creating a
cycle. Its writable paths are limited to Intercore state, Beads state,
Remontoire's own state/cache, the Codex auth file, and the T3 paths listed under
[Native T3](#native-t3-t3). It cannot write source repositories or other agent
configuration; approved experiment execution is a separate manual CLI action.

## Manual Canary

Start exactly one proposal cycle through the deployed unit:

```bash
export PATH="/usr/local/go/bin:${PATH}"
systemctl --user start remontoire.service
systemctl --user status remontoire.service --no-pager
journalctl --user -u remontoire.service -n 100 --no-pager -o cat
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" status --json
```

A candidate cycle stops at `awaiting_approval`. A no-op or failed cycle must be
terminal and carry a signed receipt. For a terminal cycle, verify its stored
evidence offline:

```bash
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" receipt show CYCLE_ID --json
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" receipt replay CYCLE_ID --json
```

Do not approve the canary until its P4 Bead, evidence contract, repository
scope, budget, and benchmark command have been reviewed. Production push,
merge, and deployment remain outside Remontoire's authority.

## Enable The Schedule

Enable the timer only after the canary and receipt checks pass:

```bash
systemctl --user enable --now remontoire.timer
systemctl --user list-timers remontoire.timer --all --no-pager
```

The timer is persistent and may immediately run a missed occurrence when first
enabled. Confirm that no cycle is already active before enabling it.

## Recovery

Intercore holds the cycle lock and durable stage state. If a service is
interrupted, inspect the latest cycle and resume that exact ID instead of
starting a second cycle:

```bash
export PATH="/usr/local/go/bin:${PATH}"
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" status --json
~/.local/bin/remontoire --config="$HOME/.config/remontoire/config.json" resume CYCLE_ID --json
```

Use the journal for process failures and the cycle receipt for decision and
evidence failures:

```bash
journalctl --user -u remontoire.service --since today --no-pager
```

## Disable Or Remove

Disable scheduling without deleting evidence:

```bash
systemctl --user disable --now remontoire.timer
```

Confirm the service is inactive before uninstalling. Uninstall removes the
binary, schemas, and units, but preserves operator config and cycle state:

```bash
systemctl --user is-active remontoire.service
scripts/install.sh --uninstall
```
