## CI 精简约定（用户于 2026-12-04 明确要求，优先于下文旧验收要求）

- 日常 CI 目标为首次 job 开始到末个 job 结束尽量不超过 5 分钟，不包含排队。冷构建如超过目标先优化缓存，不设置 5 分钟硬杀制造失败重跑。
- 一次源码提交只构建一次发布制品，复用依赖与编译缓存；默认只做短 HTTP 健康、静态资源、鉴权及本次相关的小检查。
- 界面验证默认改为 HTTP，不安装/启动 Chromium、Playwright、Selenium，不做截图或桌面/手机双矩阵。全量测试、race、性能对比、旧版重建、迁移矩阵、长时间空闲/重试观察只在用户明确要求或本次具体问题需要时单独执行。
- 不以格式、覆盖率、固定资源数字、历史回执、完整旧测试矩阵等增加日常准入门槛；真实构建错误、HTTP 失败、错误版本或损坏制品仍需修复。不得伪造未执行检查通过。
- 修改先集中完成静态审查与轻量检查，再批量提交；push 后用 gci build 复用同一请求，失败先定位同源问题，不逐项重跑或追加 dispatch。
- 保留完整源码 SHA、产物摘要、正式发布入口、现有发布/数据锁和必要健康检查。精简 CI 不改变生产账号数据、当前业务保护或应用功能。

Sub2 日常升级：合并择优上游，追加当前个性化，单次 CI debug 构建，再用隔离 HTTP 做小验证。默认不要求旧全套 backend/race/lint、cache-only 预构建或重复 trusted-cache 构建；详细旧发布器合同仅按现行消费者需要使用。

# Sub2API Server Agent Rules

Before making changes in this repository, agents must read this file and
`BRANCH_DEPLOYMENT.md`. Do not start implementation, verification, deployment,
or GitHub submission work until those project rules are understood.

Before editing source behavior, inspect the relevant implementation and tests in
the repository. Do not implement from assumptions, external rebuild attempts, or
dependency-driven exploration.

This repository is deployed on the server from GitHub-built container images.
Do not install dependencies, run package managers, compile, or build Docker
images on the server.

Do not run local test, build, package-manager, module-download, or compile
commands on the server. Verification must use GitHub Actions or already
published container metadata; do not bypass this with local dependency downloads
or local compilation.

The fork `main` branch is a clean mirror of `upstream/main`. Do not put
deployment-only files such as `AGENTS.md`, `BRANCH_DEPLOYMENT.md`, or branch
image workflows on `main`.

Production uses the `mine` branch and the image `ghcr.io/wesperez/sub2api:mine`.
It is deployed from `/root/sub2api-prod-deploy` and is the instance exposed by
the public Nginx domain `wooai.cc.cd`.

### Production container network contract

Production `sub2api-prod` has an out-of-band attachment to Docker's built-in
`bridge` network. The application container must use `172.17.0.2/16` on that
network and reach the host proxy at `172.17.0.1:10834`. This attachment is
intentionally not declared in the production Compose network list; recreating
the container removes it.

The production `/app/network-entrypoint.sh` waits for `172.17.0.2` and exits
with code `78` when the address is absent. With `restart: unless-stopped`, a
replacement started without the live bridge attachment enters a restart loop.
Therefore agents must not run generic `docker compose up`, `restart`,
`create`, `rm`, or `down` commands against the production `sub2api` service.
Read-only `config`, `ps`, `inspect`, and log commands are allowed.

When a configuration change requires replacing the production container, use
the guarded production update script or an equivalent controlled sequence:
create the replacement with `up --no-start --no-deps --force-recreate`, start
it under the entrypoint gate, immediately run
`docker network connect --gw-priority -1 bridge <container>`, and independently
verify the exact `172.17.0.2` address, host-proxy reachability, `healthy` status,
and a stable restart count. Do not add the host-proxy bridge to Compose as a
substitute for this live attachment, and do not treat Compose's `Started`
message as a successful production rollout.

Debugging uses the `debug` branch and the image
`ghcr.io/wesperez/sub2api:debug`. It is deployed from
`/root/sub2api-debug-deploy` on `127.0.0.1:13180` and must stay isolated from
production.

The host-port contract is Sub2API production/debug on `127.0.0.1:13080` /
`127.0.0.1:13081`, while Router production uses blue/green slots
`127.0.0.1:13082` / `127.0.0.1:13083`. Router has no fixed Debug port. The
Sub2API target has not yet been fully applied: until the coordinated migration
is complete, the live debug Compose mapping remains `13180`. Always inspect the
effective Compose, Nginx, and listener state before starting a fixed port.

When only Router changes, validate it through CI/mock and the unused production
candidate slot, which continues to use production Sub2API. After candidate
health, readiness, and MainPID checks but before Nginx cutover, the installed
official Codex CLI must directly exercise that candidate with the structured
semantic smoke gate for active production providers; failure leaves the active
Router and Nginx unchanged. When only Sub2API changes, test its Debug instance
directly; start a temporary isolated Router on an explicitly free non-fixed
port only when the complete Codex/Router protocol path must be covered.
Production Router must never point to Debug Sub2API.

Push to `debug` (or a validated debug `workflow_dispatch`) runs full CI in
parallel with a cache-only Docker build, then publishes debug tags only after
both succeed (`debug-sha-<40>`, then carbon-copy `debug-<12>` / `debug` when
`origin/debug` still matches). Push to `mine` does **not** build or push images.
Production `mine` / `mine-sha-<40>` tags are created only by the
`promote-debug-image.yml` workflow (exact digest carbon-copy + evidence). A
successful debug publish must upload one unexpired `debug-image-metadata`
artifact whose `debug-image.json` binds the source run, revision, SHA tag,
image, and digest; promotion must verify that binding before any mine tag. GitHub
records the operator-supplied sealed-evidence hash in the promotion receipt;
only the production apply script verifies the actual local evidence file. GitHub
Actions does not restart Compose. Production uses the guarded update script;
Debug changes only after an explicit `docker compose pull/up`. Batch deployment
documentation changes with the next normal Sub2API update instead of a
documentation-only image cycle.

The debug environment is enabled only during active debugging or testing. When
there is no active test, stop the debug compose project so it does not occupy
memory. Do not keep debug containers running as a second long-lived production
instance.

Temporary debugging commits may be pushed to GitHub only while testing the
debug image. After the test is finished, remove those temporary commits from the
remote branch history and keep only the final reviewed code.

Outside an active debug test, `debug` and `mine` must not differ in source code.
The preferred steady state is that both branches carry the same documentation
and point at the same commit. Short-lived code differences are allowed only on
`debug` during active testing; promote the final change back to `mine` and clean
up the temporary debug history afterward.

When debugging server issues:

1. Switch temporary code changes to the `debug` branch.
2. Let GitHub Actions (`docker-branch.yml`) verify + build, then publish
   `ghcr.io/wesperez/sub2api:debug-sha-<40>` (and floating `debug` when heads match).
3. Start or update only the debug environment with:

   ```bash
   cd /root/sub2api-debug-deploy
   docker compose pull sub2api
   docker compose up -d
   ```

4. After testing, stop the debug environment unless another test is active:

   ```bash
   cd /root/sub2api-debug-deploy
   docker compose stop
   ```

5. To promote a verified revision to production images, ensure `mine` and
   `debug` both point at the same 40-char SHA, then run
   `promote-debug-image.yml` on ref `mine` with `expected_revision`,
   `source_digest`, `source_run_id`, and `verification_evidence_sha256`.
   `source_run_id` must come from the sealed evidence verifier (R0-1), not from
   a separately selected successful run.
   Never manual-retag debug to mine.

Production updates must come from a promoted `mine` image only (exact binding:
revision + digest + sealed local evidence + promotion receipt):

```bash
cd /root/.codex/skills/sub2api-upgrade
bash scripts/update-sub2api.sh --apply \
  --expected-revision <40-char-git-sha> \
  --expected-digest sha256:<image-index-digest> \
  --promotion-run-id <github-actions-run-id> \
  --verification-evidence <matrix-run-dir/release-evidence.json>
```

Production rollout is manual after the matching debug image has passed its
test matrix and a successful promotion run. PostgreSQL and Redis are never
pulled or recreated as part of an application upgrade.

### Canonical source and customization delivery

Keep exactly four responsibility commits after the verified upstream base:
D1 CI/deployment and test compatibility, D2 Resin identity/recovery, D3 account
tools/Admin API, D6 gateway protocol and cancellation. Fold fixes into the
responsibility they change; do not restore retired D4/D5 or account-creation
defaults. Temporary integration refs remain only while the candidate is active.

Use an isolated worktree when the canonical checkout is dirty or owned by an
active task. Commit reviewed source locally, push with exact ref leases where
history is rewritten, and wait for the hosted CI request for that final SHA.
After final mine/debug delivery, fetch and update `/root/sub2api-repo` to that
exact remote SHA. Verify clean status and `HEAD == origin/mine == origin/debug`;
preserve and reconcile active or unique edits before updating a dirty checkout.
Record source delivery separately from the deployed revision and digest.
