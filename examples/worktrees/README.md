# Worktrees

Every Git worktree is its own Hum project, so each one can run the same `hum.yaml` at once. Hum does not assign ports: this example commits `PORT=8810` in `.env`, then lets a Git-ignored `.env.local` override it. Requires `python3`.

```sh
echo PORT=8811 > examples/worktrees/.env.local
hum -F examples/worktrees/hum.yaml up --detach
curl -I http://127.0.0.1:8811/
```

If `.env.local` is missing, `hum up` falls back to the committed `.env` value. `web` declares `ready: {listen: true}` so `hum up` and `after` wait for this worktree's own process group to hold a TCP listener on whatever port it bound. A literal `http` or `tcp` target (such as `127.0.0.1:8810`) does not expand `$PORT`, so another worktree listening on the default port would satisfy the probe — or the probe would time out once that default port is unused. When a literal `ready.http` or `ready.tcp` probe is answered by another worktree's Hum process, `hum up` still reports `ready` but prints a stderr warning naming the holder and adds `readiness_target_holder` to `--json` and MCP `up` results — stop the other worktree or switch to `ready: {listen: true}` / override the port and readiness target unless you meant to share that service. A port collision fails loudly when the server binds; use `hum status web` to inspect the listener if the app silently falls back to another port. Be aware that a default service URL can still connect one worktree to another worktree's service. To fail launch preflight whenever the local override is missing, list `.env.local` as a plain string instead of `{path: .env.local, required: false}`.

## With Git

Pick a free port for each new worktree:

```sh
git worktree add .worktrees/feature -b feature
echo PORT=8811 > .worktrees/feature/.env.local
hum -C .worktrees/feature up --detach
```

## With Worktrunk

Copy [`wt.toml`](wt.toml) to `.config/wt.toml`. Its `pre-start` hook writes `.env.local` in every new worktree:

```sh
wt hook pre-start                                # once, for the main checkout
wt switch --create feature -x hum -- up --detach # writes .env.local, then starts
```

Its `pre-remove` hook runs `hum down`, so `wt remove` and `wt merge` stop the worktree's processes before deleting the checkout.

Two branches can hash to the same port. If a launch reports `address already in use`, inspect the machine-wide Hum groups from either worktree with `hum list --port 8810`. The result shows the owning project selector; incomplete inspections are called out separately. Hum never reports non-Hum holders. Then edit one worktree's `.env.local` if needed.
