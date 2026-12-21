# Worktrees

Every Git worktree is its own Hum project, so each one can run the same `hum.yaml` at once. This example runs a three-step stack with `python3` only: `migrate` creates a SQLite database at `DATABASE_PATH`, `api` serves from it on `API_PORT`, and `web` serves on `PORT` by calling `API_URL`. Hum does not assign ports or URLs: `.env` commits defaults (`PORT`, `API_PORT`, `API_URL`, and a worktree-relative `DATABASE_PATH`), and a Git-ignored `.env.local` overrides the per-worktree values.

The isolation rule has two halves: **every address one service uses to reach another is generated together with the port it points at**, and **data paths are relative to the worktree**. Leaving a second service on its default port, keeping a default `API_URL`, or pointing two worktrees at the same database couples them again.

```sh
cat <<'EOF' > examples/worktrees/.env.local
PORT=8820
API_PORT=8821
API_URL=http://127.0.0.1:8821
EOF
hum -F examples/worktrees/hum.yaml up --detach
curl http://127.0.0.1:8820/
```

If `.env.local` is missing, `hum up` falls back to the committed `.env` values. `api` and `web` declare `ready: {listen: true}` so `hum up` and `after` wait for this worktree's own process group to hold a TCP listener on whatever port it bound. A literal `http` or `tcp` target (such as `127.0.0.1:8810`) does not expand `$PORT`, so another worktree listening on the default port would satisfy the probe — or the probe would time out once that default port is unused. When a literal `ready.http` or `ready.tcp` probe is answered by another worktree's Hum process, `hum up` still reports `ready` but prints a stderr warning naming the holder and adds `readiness_target_holder` to `--json` and MCP `up` results — stop the other worktree or switch to `ready: {listen: true}` / override the port and readiness target unless you meant to share that service. A port collision fails loudly when the server binds; use `hum status web` to inspect the listener if the app silently falls back to another port. To fail launch preflight whenever the local override is missing, list `.env.local` as a plain string instead of `{path: .env.local, required: false}`.

## With Git

Pick free ports for each new worktree and write `API_URL` alongside `API_PORT`:

```sh
git worktree add .worktrees/feature -b feature
cat <<'EOF' > .worktrees/feature/.env.local
PORT=8820
API_PORT=8821
API_URL=http://127.0.0.1:8821
EOF
hum -C .worktrees/feature up --detach
```

## With Worktrunk

Copy [`wt.toml`](wt.toml) to `.config/wt.toml`. Its `pre-start` hook writes `PORT`, `API_PORT`, and `API_URL` to `.env.local` in every new worktree:

```sh
wt hook pre-start                                # once, for the main checkout
wt switch --create feature -x hum -- up --detach # writes .env.local, then starts
```

Its `pre-remove` hook runs `hum down`, so `wt remove` and `wt merge` stop the worktree's processes before deleting the checkout.

### Postgres variant

When the database lives in a shared Postgres server instead of a file inside the worktree, name each worktree's database with `{{ branch | sanitize_db }}`, clone a template database in `pre-start`, and drop it in `pre-remove`:

```toml
[pre-start]
env = """
cat <<'EOF' > .env.local
PORT={{ branch | hash_port }}
API_PORT={{ (branch ~ '-api') | hash_port }}
API_URL=http://127.0.0.1:{{ (branch ~ '-api') | hash_port }}
DATABASE_URL=postgres://127.0.0.1:5432/{{ branch | sanitize_db }}
EOF
"""
db = "psql -tAc \"SELECT 1 FROM pg_database WHERE datname='{{ branch | sanitize_db }}'\" | grep -q 1 || createdb -T app_template {{ branch | sanitize_db }}"

[pre-remove]
hum = "hum down"
db = "dropdb --if-exists {{ branch | sanitize_db }}"
```

Two branches can hash to the same port. If a launch reports `address already in use`, inspect the machine-wide Hum groups from either worktree with `hum list --port 8810`. The result shows the owning project selector; incomplete inspections are called out separately. Hum never reports non-Hum holders. Then edit one worktree's `.env.local` if needed.
